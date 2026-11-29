package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/reportportal/goRP/v5/pkg/gorp"
	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// How many log lines are collected before they are sent to ReportPortal in one request.
// Logs are also sent just before a test finishes, so they never arrive after its result.
const logBatchSize = 10

// How many package-level output lines we remember for a package that has no suite yet.
// They are only used if that package fails (for example, a build error).
const maxPendingLines = 50

// rpClient is the part of the goRP client that we use.
// *gorp.ReportingClient fits it. The tests use a fake one.
type rpClient interface {
	StartLaunch(ctx context.Context, rq *openapi.StartLaunchRQ) (*openapi.EntryCreatedAsyncRS, error)
	FinishLaunch(ctx context.Context, id string, rq *openapi.FinishExecutionRQ) (*openapi.FinishLaunchRS, error)
	StartTest(ctx context.Context, rq *openapi.StartTestItemRQ) (*openapi.EntryCreatedAsyncRS, error)
	StartChildTest(ctx context.Context, parent string, rq *openapi.StartTestItemRQ) (*openapi.EntryCreatedAsyncRS, error)
	FinishTest(ctx context.Context, id string, rq *openapi.FinishTestItemRQ) (*openapi.OperationCompletionRS, error)
	SaveLogs(ctx context.Context, logs ...*openapi.SaveLogRQ) (*openapi.EntryCreatedAsyncRS, error)
}

// testEvent is one line of `go test -json`.
type testEvent struct {
	Time    time.Time `json:"Time"`
	Action  string    `json:"Action"`
	Package string    `json:"Package"`
	Test    string    `json:"Test"`
	Output  string    `json:"Output"`
}

// item is a suite (one Go package) or a test that we started in ReportPortal.
type item struct {
	id   string
	pkg  string
	done bool
}

// reporter turns `go test -json` events into ReportPortal calls.
// Every event is sent as soon as it arrives, so the page updates while the tests run.
type reporter struct {
	ctx        context.Context
	client     rpClient
	launchName string
	attrs      []openapi.ItemAttributesRQ

	launchID string
	suites   map[string]*item
	tests    map[string]*item
	logs     []*openapi.SaveLogRQ
	pending  map[string][]string // package output seen before the suite exists

	failedTests  int
	failedPkgs   int
	interrupted  int
	lastEventAt  time.Time
	launchClosed bool
}

func newReporter(ctx context.Context, client rpClient, launchName string, attrs []openapi.ItemAttributesRQ) *reporter {
	return &reporter{
		ctx:        ctx,
		client:     client,
		launchName: launchName,
		attrs:      attrs,
		suites:     map[string]*item{},
		tests:      map[string]*item{},
		pending:    map[string][]string{},
	}
}

// Failed says whether any test or package failed.
func (r *reporter) Failed() bool {
	return r.failedTests > 0 || r.failedPkgs > 0
}

// handle reports one event. An error means that ReportPortal did not accept something.
// The caller should show a warning and keep reading, so that `go test` is never blocked.
func (r *reporter) handle(ev testEvent) error {
	if ev.Package == "" {
		return nil
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	r.lastEventAt = ev.Time

	switch ev.Action {
	case "start", "run", "output", "pass", "fail", "skip":
	default: // pause, cont, bench: nothing to report
		return nil
	}

	if err := r.ensureLaunch(ev.Time); err != nil {
		return err
	}

	switch ev.Action {
	case "start":
		return nil
	case "run":
		return r.startTest(ev)
	case "output":
		return r.addLog(ev)
	case "pass":
		return r.finishAny(ev, gorp.Statuses.Passed)
	case "fail":
		return r.finishAny(ev, gorp.Statuses.Failed)
	case "skip":
		return r.finishAny(ev, gorp.Statuses.Skipped)
	}
	return nil
}

func (r *reporter) ensureLaunch(t time.Time) error {
	if r.launchID != "" {
		return nil
	}
	rs, err := r.client.StartLaunch(r.ctx, &openapi.StartLaunchRQ{
		Name:       r.launchName,
		StartTime:  t,
		Attributes: r.attrs,
		Mode:       openapi.PtrString(string(gorp.LaunchModes.Default)),
	})
	if err != nil {
		return fmt.Errorf("start launch: %w", err)
	}
	r.launchID = *rs.Id
	return nil
}

func (r *reporter) ensureSuite(pkg string, t time.Time) (*item, error) {
	if s, ok := r.suites[pkg]; ok {
		return s, nil
	}
	rs, err := r.client.StartTest(r.ctx, &openapi.StartTestItemRQ{
		Name:       pkg,
		StartTime:  t,
		LaunchUuid: r.launchID,
		HasStats:   openapi.PtrBool(true),
		Type:       string(gorp.TestItemTypes.Suite),
		Retry:      openapi.PtrBool(false),
	})
	if err != nil {
		return nil, fmt.Errorf("start suite %s: %w", pkg, err)
	}
	s := &item{id: *rs.Id, pkg: pkg}
	r.suites[pkg] = s
	return s, nil
}

func testKey(ev testEvent) string { return ev.Package + "/" + ev.Test }

func (r *reporter) startTest(ev testEvent) error {
	if ev.Test == "" {
		return nil
	}
	key := testKey(ev)
	if _, ok := r.tests[key]; ok {
		return nil
	}
	suite, err := r.ensureSuite(ev.Package, ev.Time)
	if err != nil {
		return err
	}
	rs, err := r.client.StartChildTest(r.ctx, suite.id, &openapi.StartTestItemRQ{
		Name:       ev.Test,
		StartTime:  ev.Time,
		LaunchUuid: r.launchID,
		HasStats:   openapi.PtrBool(true),
		UniqueId:   openapi.PtrString(key),
		CodeRef:    openapi.PtrString(key),
		TestCaseId: openapi.PtrString(key),
		Type:       string(gorp.TestItemTypes.Test),
		Retry:      openapi.PtrBool(false),
	})
	if err != nil {
		return fmt.Errorf("start test %s: %w", key, err)
	}
	r.tests[key] = &item{id: *rs.Id, pkg: ev.Package}
	return nil
}

func (r *reporter) addLog(ev testEvent) error {
	msg := strings.TrimRight(ev.Output, "\r\n")
	if msg == "" {
		return nil
	}

	var target *item
	if ev.Test != "" {
		target = r.tests[testKey(ev)]
	} else {
		target = r.suites[ev.Package]
	}
	if target == nil {
		// No item to attach this line to. Keep a few package lines for a possible build error.
		if ev.Test == "" && len(r.pending[ev.Package]) < maxPendingLines {
			r.pending[ev.Package] = append(r.pending[ev.Package], msg)
		}
		return nil
	}

	r.logs = append(r.logs, r.logRQ(target.id, msg, ev.Time))
	if len(r.logs) >= logBatchSize {
		return r.flushLogs()
	}
	return nil
}

func (r *reporter) logRQ(itemID, msg string, t time.Time) *openapi.SaveLogRQ {
	level := gorp.LogLevelInfo
	if isErrorLine(msg) {
		level = gorp.LogLevelError
	}
	return &openapi.SaveLogRQ{
		ItemUuid:   openapi.PtrString(itemID),
		LaunchUuid: r.launchID,
		Level:      openapi.PtrString(level),
		Time:       t,
		Message:    openapi.PtrString(msg),
	}
}

func isErrorLine(msg string) bool {
	trimmed := strings.TrimSpace(msg)
	return strings.HasPrefix(trimmed, "--- FAIL") ||
		strings.HasPrefix(trimmed, "FAIL") ||
		strings.HasPrefix(trimmed, "panic:")
}

func (r *reporter) flushLogs() error {
	if len(r.logs) == 0 {
		return nil
	}
	batch := r.logs
	r.logs = nil
	if _, err := r.client.SaveLogs(r.ctx, batch...); err != nil {
		return fmt.Errorf("save %d log lines: %w", len(batch), err)
	}
	return nil
}

// finishAny finishes a test (when the event has a test name) or a whole package.
func (r *reporter) finishAny(ev testEvent, status gorp.Status) error {
	if ev.Test == "" {
		return r.finishPackage(ev, status)
	}
	return r.finishTest(ev, status)
}

func (r *reporter) finishTest(ev testEvent, status gorp.Status) error {
	if _, ok := r.tests[testKey(ev)]; !ok {
		// A result without a "run" line before it. Start the test first, so it is not lost.
		if err := r.startTest(ev); err != nil {
			return err
		}
	}
	it := r.tests[testKey(ev)]
	if it.done {
		return nil
	}
	flushErr := r.flushLogs() // logs first, so they never arrive after the result
	err := r.closeItem(it, status, ev.Time)
	if status == gorp.Statuses.Failed {
		r.failedTests++
	}
	if err != nil {
		return err
	}
	return flushErr
}

func (r *reporter) finishPackage(ev testEvent, status gorp.Status) error {
	suite := r.suites[ev.Package]
	if suite == nil {
		// A package with no tests. Only report it if it failed (for example, a build error).
		if status != gorp.Statuses.Failed {
			delete(r.pending, ev.Package)
			return nil
		}
		var err error
		if suite, err = r.ensureSuite(ev.Package, ev.Time); err != nil {
			return err
		}
		for _, line := range r.pending[ev.Package] {
			r.logs = append(r.logs, r.logRQ(suite.id, line, ev.Time))
		}
	}
	delete(r.pending, ev.Package)

	var firstErr error
	// A test that never got a result (for example after a panic) must not stay "running".
	for _, it := range r.tests {
		if it.pkg == ev.Package && !it.done {
			r.interrupted++
			if err := r.closeItem(it, gorp.Statuses.Interrupted, ev.Time); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if err := r.flushLogs(); err != nil && firstErr == nil {
		firstErr = err
	}
	if status == gorp.Statuses.Failed {
		r.failedPkgs++
	}
	if err := r.closeItem(suite, status, ev.Time); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (r *reporter) closeItem(it *item, status gorp.Status, t time.Time) error {
	it.done = true
	_, err := r.client.FinishTest(r.ctx, it.id, &openapi.FinishTestItemRQ{
		EndTime:    t,
		Status:     status.Ptr(),
		LaunchUuid: r.launchID,
	})
	if err != nil {
		return fmt.Errorf("finish item %s: %w", it.id, err)
	}
	return nil
}

// finish is called when the input ends. It closes everything that is still open and
// ends the launch with the real result (not always "passed").
func (r *reporter) finish() error {
	if r.launchID == "" || r.launchClosed {
		return nil
	}
	r.launchClosed = true

	var firstErr error
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	keep(r.flushLogs())
	for _, it := range r.tests {
		if !it.done {
			r.interrupted++
			keep(r.closeItem(it, gorp.Statuses.Interrupted, r.lastEventAt))
		}
	}
	for _, s := range r.suites {
		if !s.done {
			keep(r.closeItem(s, gorp.Statuses.Interrupted, r.lastEventAt))
		}
	}

	status := gorp.Statuses.Passed
	switch {
	case r.Failed():
		status = gorp.Statuses.Failed
	case r.interrupted > 0:
		status = gorp.Statuses.Interrupted
	}
	_, err := r.client.FinishLaunch(r.ctx, r.launchID, &openapi.FinishExecutionRQ{
		Status:  status.Ptr(),
		EndTime: r.lastEventAt,
	})
	if err != nil {
		keep(fmt.Errorf("finish launch: %w", err))
	}
	return firstErr
}
