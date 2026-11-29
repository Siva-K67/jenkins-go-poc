package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// fakeClient records every call, in order, and can be told to fail.
type fakeClient struct {
	calls       []string
	nextID      int
	failStart   bool // StartChildTest fails
	failLaunch  bool // StartLaunch fails
	statusByID  map[string]string
	nameByID    map[string]string
	logMessages map[string][]string // item id -> messages
	logLevels   map[string][]string
	launchState string
}

func newFake() *fakeClient {
	return &fakeClient{
		statusByID:  map[string]string{},
		nameByID:    map[string]string{},
		logMessages: map[string][]string{},
		logLevels:   map[string][]string{},
	}
}

func (f *fakeClient) id(prefix string) *string {
	f.nextID++
	s := fmt.Sprintf("%s-%d", prefix, f.nextID)
	return &s
}

func (f *fakeClient) StartLaunch(_ context.Context, rq *openapi.StartLaunchRQ) (*openapi.EntryCreatedAsyncRS, error) {
	f.calls = append(f.calls, "launch-start:"+rq.Name)
	if f.failLaunch {
		return nil, errors.New("server down")
	}
	return &openapi.EntryCreatedAsyncRS{Id: f.id("launch")}, nil
}

func (f *fakeClient) FinishLaunch(_ context.Context, _ string, rq *openapi.FinishExecutionRQ) (*openapi.FinishLaunchRS, error) {
	f.launchState = *rq.Status
	f.calls = append(f.calls, "launch-finish:"+*rq.Status)
	return &openapi.FinishLaunchRS{}, nil
}

func (f *fakeClient) StartTest(_ context.Context, rq *openapi.StartTestItemRQ) (*openapi.EntryCreatedAsyncRS, error) {
	id := f.id("suite")
	f.nameByID[*id] = rq.Name
	f.calls = append(f.calls, "suite-start:"+rq.Name)
	return &openapi.EntryCreatedAsyncRS{Id: id}, nil
}

func (f *fakeClient) StartChildTest(_ context.Context, _ string, rq *openapi.StartTestItemRQ) (*openapi.EntryCreatedAsyncRS, error) {
	if f.failStart {
		return nil, errors.New("rejected")
	}
	id := f.id("test")
	f.nameByID[*id] = rq.Name
	f.calls = append(f.calls, "test-start:"+rq.Name)
	return &openapi.EntryCreatedAsyncRS{Id: id}, nil
}

func (f *fakeClient) FinishTest(_ context.Context, id string, rq *openapi.FinishTestItemRQ) (*openapi.OperationCompletionRS, error) {
	f.statusByID[id] = *rq.Status
	f.calls = append(f.calls, "finish:"+f.nameByID[id]+":"+*rq.Status)
	return &openapi.OperationCompletionRS{}, nil
}

func (f *fakeClient) SaveLogs(_ context.Context, logs ...*openapi.SaveLogRQ) (*openapi.EntryCreatedAsyncRS, error) {
	for _, l := range logs {
		f.logMessages[*l.ItemUuid] = append(f.logMessages[*l.ItemUuid], *l.Message)
		f.logLevels[*l.ItemUuid] = append(f.logLevels[*l.ItemUuid], *l.Level)
	}
	f.calls = append(f.calls, fmt.Sprintf("logs:%d", len(logs)))
	return &openapi.EntryCreatedAsyncRS{Id: f.id("log")}, nil
}

var t0 = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

func ev(action, pkg, test, output string) testEvent {
	return testEvent{Time: t0, Action: action, Package: pkg, Test: test, Output: output}
}

func feed(t *testing.T, r *reporter, events ...testEvent) {
	t.Helper()
	for _, e := range events {
		if err := r.handle(e); err != nil {
			t.Fatalf("handle(%s %s): %v", e.Action, e.Test, err)
		}
	}
}

func contains(calls []string, want string) bool {
	for _, c := range calls {
		if c == want {
			return true
		}
	}
	return false
}

func indexOf(calls []string, want string) int {
	for i, c := range calls {
		if c == want {
			return i
		}
	}
	return -1
}

func TestPassingRunEndsPassed(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r,
		ev("start", "pkg", "", ""),
		ev("run", "pkg", "TestA", ""),
		ev("pass", "pkg", "TestA", ""),
		ev("pass", "pkg", "", ""),
	)
	if err := r.finish(); err != nil {
		t.Fatal(err)
	}
	if f.launchState != "PASSED" || r.Failed() {
		t.Fatalf("launch = %q, failed = %v", f.launchState, r.Failed())
	}
	for _, want := range []string{"launch-start:run", "suite-start:pkg", "test-start:TestA", "finish:TestA:PASSED", "finish:pkg:PASSED"} {
		if !contains(f.calls, want) {
			t.Errorf("missing call %q in %v", want, f.calls)
		}
	}
}

// The test starts in ReportPortal on its "run" event, long before it ends.
// This is what makes the page live.
func TestTestIsStartedBeforeItEnds(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r, ev("start", "pkg", "", ""), ev("run", "pkg", "TestSlow", ""))

	if !contains(f.calls, "test-start:TestSlow") {
		t.Fatalf("test was not started yet: %v", f.calls)
	}
	if contains(f.calls, "finish:TestSlow:PASSED") {
		t.Fatalf("test must not be finished yet: %v", f.calls)
	}
}

// Gap 1 in goRP: skipped tests stayed "running" forever.
func TestSkippedTestIsReportedAsSkipped(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r,
		ev("run", "pkg", "TestMaybe", ""),
		ev("skip", "pkg", "TestMaybe", ""),
		ev("pass", "pkg", "", ""),
	)
	_ = r.finish()
	if !contains(f.calls, "finish:TestMaybe:SKIPPED") {
		t.Fatalf("skipped test not finished as SKIPPED: %v", f.calls)
	}
	if f.launchState != "PASSED" {
		t.Fatalf("a skipped test must not fail the launch, got %q", f.launchState)
	}
}

// Gap 2 in goRP: the launch always ended as PASSED.
func TestFailedTestFailsTheLaunch(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r,
		ev("run", "pkg", "TestBad", ""),
		ev("fail", "pkg", "TestBad", ""),
		ev("fail", "pkg", "", ""),
	)
	_ = r.finish()
	if f.launchState != "FAILED" || !r.Failed() {
		t.Fatalf("launch = %q, failed = %v", f.launchState, r.Failed())
	}
	if !contains(f.calls, "finish:TestBad:FAILED") || !contains(f.calls, "finish:pkg:FAILED") {
		t.Fatalf("calls: %v", f.calls)
	}
}

// A test that never got a result (for example after a panic) must not stay "running".
func TestOpenTestIsInterruptedWhenPackageEnds(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r,
		ev("run", "pkg", "TestPanics", ""),
		ev("fail", "pkg", "", ""),
	)
	_ = r.finish()
	if !contains(f.calls, "finish:TestPanics:INTERRUPTED") {
		t.Fatalf("calls: %v", f.calls)
	}
	if f.launchState != "FAILED" {
		t.Fatalf("launch = %q", f.launchState)
	}
}

// The input stops before the end (for example, the build was killed).
func TestInputEndsEarly(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r, ev("run", "pkg", "TestLong", ""))
	if err := r.finish(); err != nil {
		t.Fatal(err)
	}
	if !contains(f.calls, "finish:TestLong:INTERRUPTED") || !contains(f.calls, "finish:pkg:INTERRUPTED") {
		t.Fatalf("calls: %v", f.calls)
	}
	if f.launchState != "INTERRUPTED" {
		t.Fatalf("launch = %q", f.launchState)
	}
}

func TestNoEventsMeansNoLaunch(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	if err := r.finish(); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("expected no calls, got %v", f.calls)
	}
}

func TestLogsAreSentBeforeTheResult(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r,
		ev("run", "pkg", "TestLog", ""),
		ev("output", "pkg", "TestLog", "=== RUN   TestLog\n"),
		ev("output", "pkg", "TestLog", "--- FAIL: TestLog (0.00s)\n"),
		ev("output", "pkg", "TestLog", "    x_test.go:5: boom\n"),
		ev("fail", "pkg", "TestLog", ""),
	)
	logAt := indexOf(f.calls, "logs:3")
	finishAt := indexOf(f.calls, "finish:TestLog:FAILED")
	if logAt < 0 || finishAt < 0 || logAt > finishAt {
		t.Fatalf("logs must come before the result: %v", f.calls)
	}

	var id string
	for k, name := range f.nameByID {
		if name == "TestLog" {
			id = k
		}
	}
	msgs, levels := f.logMessages[id], f.logLevels[id]
	if len(msgs) != 3 || msgs[0] != "=== RUN   TestLog" {
		t.Fatalf("messages: %q", msgs)
	}
	if levels[0] != "INFO" || levels[1] != "ERROR" {
		t.Fatalf("levels: %v", levels)
	}
}

func TestLogsAreSentInBatches(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r, ev("run", "pkg", "TestMany", ""))
	for i := 0; i < logBatchSize; i++ {
		feed(t, r, ev("output", "pkg", "TestMany", fmt.Sprintf("line %d\n", i)))
	}
	if !contains(f.calls, fmt.Sprintf("logs:%d", logBatchSize)) {
		t.Fatalf("a full batch must be sent without waiting: %v", f.calls)
	}
}

// A package that does not build has no tests. It must still show up as failed,
// with its error text.
func TestBuildErrorShowsAsFailedPackage(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r,
		ev("start", "broken", "", ""),
		ev("output", "broken", "", "broken.go:3: undefined: x\n"),
		ev("fail", "broken", "", ""),
	)
	_ = r.finish()
	if !contains(f.calls, "suite-start:broken") || !contains(f.calls, "finish:broken:FAILED") {
		t.Fatalf("calls: %v", f.calls)
	}
	var id string
	for k, name := range f.nameByID {
		if name == "broken" {
			id = k
		}
	}
	if got := f.logMessages[id]; len(got) != 1 || !strings.Contains(got[0], "undefined: x") {
		t.Fatalf("build error text not attached: %q", got)
	}
	if f.launchState != "FAILED" {
		t.Fatalf("launch = %q", f.launchState)
	}
}

// A package with no test files is not worth a row.
func TestPackageWithoutTestsIsNotReported(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r,
		ev("start", "empty", "", ""),
		ev("output", "empty", "", "?   \tempty\t[no test files]\n"),
		ev("skip", "empty", "", ""),
	)
	_ = r.finish()
	for _, c := range f.calls {
		if strings.HasPrefix(c, "suite-start") {
			t.Fatalf("no suite expected, got %v", f.calls)
		}
	}
}

func TestSubtestsAreReportedWithTheirFullName(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r,
		ev("run", "pkg", "TestTodo", ""),
		ev("run", "pkg", "TestTodo/create", ""),
		ev("pass", "pkg", "TestTodo/create", ""),
		ev("pass", "pkg", "TestTodo", ""),
	)
	if !contains(f.calls, "test-start:TestTodo/create") || !contains(f.calls, "finish:TestTodo/create:PASSED") {
		t.Fatalf("calls: %v", f.calls)
	}
}

func TestRunningTheSameTestTwiceDoesNotStartItTwice(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r, ev("run", "pkg", "TestA", ""), ev("run", "pkg", "TestA", ""))
	starts := 0
	for _, c := range f.calls {
		if c == "test-start:TestA" {
			starts++
		}
	}
	if starts != 1 {
		t.Fatalf("started %d times", starts)
	}
}

func TestResultWithoutRunLineIsNotLost(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	feed(t, r, ev("pass", "pkg", "TestLate", ""))
	if !contains(f.calls, "finish:TestLate:PASSED") {
		t.Fatalf("calls: %v", f.calls)
	}
}

// ---- reading the input (process) ----

const realisticInput = `{"Time":"2026-01-01T10:00:00Z","Action":"start","Package":"example.com/p"}
{"Time":"2026-01-01T10:00:00Z","Action":"run","Package":"example.com/p","Test":"TestOne"}
{"Time":"2026-01-01T10:00:00Z","Action":"output","Package":"example.com/p","Test":"TestOne","Output":"=== RUN   TestOne\n"}
{"Time":"2026-01-01T10:00:01Z","Action":"output","Package":"example.com/p","Test":"TestOne","Output":"--- PASS: TestOne (1.00s)\n"}
{"Time":"2026-01-01T10:00:01Z","Action":"pass","Package":"example.com/p","Test":"TestOne","Elapsed":1}
{"Time":"2026-01-01T10:00:01Z","Action":"run","Package":"example.com/p","Test":"TestTwo"}
{"Time":"2026-01-01T10:00:01Z","Action":"skip","Package":"example.com/p","Test":"TestTwo","Elapsed":0}
{"Time":"2026-01-01T10:00:01Z","Action":"output","Package":"example.com/p","Output":"PASS\n"}
{"Time":"2026-01-01T10:00:01Z","Action":"pass","Package":"example.com/p","Elapsed":1.1}
`

func TestProcessReadsRealisticInput(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	var out, warn bytes.Buffer

	if err := process(strings.NewReader(realisticInput), &out, &warn, r, false); err != nil {
		t.Fatal(err)
	}
	if warn.Len() != 0 {
		t.Fatalf("unexpected warnings: %s", warn.String())
	}
	for _, want := range []string{"finish:TestOne:PASSED", "finish:TestTwo:SKIPPED", "finish:example.com/p:PASSED", "launch-finish:PASSED"} {
		if !contains(f.calls, want) {
			t.Errorf("missing %q in %v", want, f.calls)
		}
	}
	// The normal test text is still shown, so a Jenkins console stays readable.
	if !strings.Contains(out.String(), "=== RUN   TestOne") || !strings.Contains(out.String(), "--- PASS: TestOne") {
		t.Fatalf("test output was not printed: %q", out.String())
	}
}

func TestProcessQuietHidesTestOutput(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	var out, warn bytes.Buffer
	if err := process(strings.NewReader(realisticInput), &out, &warn, r, true); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected no output, got %q", out.String())
	}
}

func TestProcessKeepsLastLineWithoutNewline(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	input := strings.TrimSuffix(realisticInput, "\n")
	var out, warn bytes.Buffer
	if err := process(strings.NewReader(input), &out, &warn, r, true); err != nil {
		t.Fatal(err)
	}
	if !contains(f.calls, "finish:example.com/p:PASSED") {
		t.Fatalf("last line was lost: %v", f.calls)
	}
}

func TestProcessPrintsLinesThatAreNotEvents(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	var out, warn bytes.Buffer
	input := "# example.com/p\n./x.go:3:1: syntax error\n" + realisticInput
	if err := process(strings.NewReader(input), &out, &warn, r, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "syntax error") {
		t.Fatalf("build message was hidden: %q", out.String())
	}
}

func TestProcessHandlesVeryLongLines(t *testing.T) {
	f := newFake()
	r := newReporter(context.Background(), f, "run", nil)
	var out, warn bytes.Buffer
	long := strings.Repeat("x", 200_000)
	input := `{"Time":"2026-01-01T10:00:00Z","Action":"run","Package":"p","Test":"TestBig"}` + "\n" +
		`{"Time":"2026-01-01T10:00:00Z","Action":"output","Package":"p","Test":"TestBig","Output":"` + long + `\n"}` + "\n" +
		`{"Time":"2026-01-01T10:00:00Z","Action":"pass","Package":"p","Test":"TestBig"}` + "\n"
	if err := process(strings.NewReader(input), &out, &warn, r, true); err != nil {
		t.Fatal(err)
	}
	if !contains(f.calls, "finish:TestBig:PASSED") {
		t.Fatalf("calls: %v", f.calls)
	}
}

// If ReportPortal is down, we only warn. We still read everything and still know
// whether the tests failed, so the build result is right.
func TestProcessSurvivesReportPortalFailing(t *testing.T) {
	f := newFake()
	f.failLaunch = true
	r := newReporter(context.Background(), f, "run", nil)
	var out, warn bytes.Buffer
	input := `{"Time":"2026-01-01T10:00:00Z","Action":"run","Package":"p","Test":"TestX"}` + "\n" +
		`{"Time":"2026-01-01T10:00:01Z","Action":"fail","Package":"p","Test":"TestX"}` + "\n"

	if err := process(strings.NewReader(input), &out, &warn, r, true); err != nil {
		t.Fatalf("a reporting problem must not stop reading: %v", err)
	}
	if !strings.Contains(warn.String(), "server down") {
		t.Fatalf("expected a warning, got %q", warn.String())
	}
}

func TestWarningsAreLimited(t *testing.T) {
	f := newFake()
	f.failLaunch = true
	r := newReporter(context.Background(), f, "run", nil)
	var out, warn bytes.Buffer
	var input strings.Builder
	for i := 0; i < 50; i++ {
		input.WriteString(`{"Time":"2026-01-01T10:00:00Z","Action":"run","Package":"p","Test":"T"}` + "\n")
	}
	if err := process(strings.NewReader(input.String()), &out, &warn, r, true); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(warn.String(), "\n"); got != maxWarnings+1 {
		t.Fatalf("expected %d warning lines, got %d:\n%s", maxWarnings+1, got, warn.String())
	}
}

func TestMissingSettingsGiveExitCode2(t *testing.T) {
	t.Setenv("GORP_HOST", "")
	t.Setenv("GORP_PROJECT", "")
	t.Setenv("GORP_API_KEY", "")
	var out, errOut bytes.Buffer
	code := realMain(nil, strings.NewReader(""), &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d", code)
	}
	for _, want := range []string{"-host", "-project", "GORP_API_KEY"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("message should mention %s: %q", want, errOut.String())
		}
	}
}

func TestParseAttrs(t *testing.T) {
	got := parseAttrs([]string{"env:ci", "smoke"})
	if len(got) != 2 {
		t.Fatalf("got %d attrs", len(got))
	}
	if got[0].GetKey() != "env" || got[0].GetValue() != "ci" {
		t.Errorf("first attr: %q=%q", got[0].GetKey(), got[0].GetValue())
	}
	if got[1].GetKey() != "" || got[1].GetValue() != "smoke" {
		t.Errorf("second attr: %q=%q", got[1].GetKey(), got[1].GetValue())
	}
}
