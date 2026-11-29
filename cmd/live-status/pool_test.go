package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Every fake build has this log: two tests, one passes and one fails. It is 80 bytes long,
// and the fake Jenkins hands it out 30 bytes at a time, so each build needs 3 reads and
// the pieces are cut in the middle of lines.
const buildLog = "=== RUN   TestA\n" +
	"--- PASS: TestA (1.00s)\n" +
	"=== RUN   TestB\n" +
	"--- FAIL: TestB (2.00s)\n"

const chunkSize = 30

type fakeBuild struct {
	Number   int  `json:"number"`
	Building bool `json:"building"`
}

type fakeOpts struct {
	delay  time.Duration                   // how long Jenkins takes to answer a log read
	list   func(call int) []fakeBuild      // the builds list; call counts from 1
	hold   func(build, listCalls int) bool // keep a build running with no new text yet
	status func(build int) int             // an HTTP error code for a build's log (0 = fine)
}

// fakeJenkins is a Jenkins that also counts how many log reads run at the same moment.
type fakeJenkins struct {
	t    *testing.T
	opts fakeOpts
	srv  *httptest.Server

	mu          sync.Mutex
	listCalls   int
	logReads    int
	inFlight    int
	maxInFlight int
	requested   map[int]int // build number -> log reads
}

func newFakeJenkins(t *testing.T, opts fakeOpts) *fakeJenkins {
	f := &fakeJenkins{t: t, opts: opts, requested: map[int]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeJenkins) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/job/go-test-poc/api/json" {
		if got := r.URL.Query().Get("tree"); got != "builds[number,building]{0,50}" {
			f.t.Errorf("tree = %q", got)
		}
		f.mu.Lock()
		f.listCalls++
		call := f.listCalls
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"builds": f.opts.list(call)})
		return
	}

	var build int
	if _, err := fmt.Sscanf(r.URL.Path, "/job/go-test-poc/%d/logText/progressiveText", &build); err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	f.mu.Lock()
	f.inFlight++
	if f.inFlight > f.maxInFlight {
		f.maxInFlight = f.inFlight
	}
	f.logReads++
	f.requested[build]++
	listCalls := f.listCalls
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()

	time.Sleep(f.opts.delay)
	if f.opts.status != nil {
		if code := f.opts.status(build); code != 0 {
			w.WriteHeader(code)
			return
		}
	}

	start, _ := strconv.Atoi(r.URL.Query().Get("start"))
	if f.opts.hold != nil && f.opts.hold(build, listCalls) {
		w.Header().Set("X-Text-Size", strconv.Itoa(start))
		w.Header().Set("X-More-Data", "true")
		return
	}
	end := min(start+chunkSize, len(buildLog))
	w.Header().Set("X-Text-Size", strconv.Itoa(end))
	w.Header().Set("X-More-Data", strconv.FormatBool(end < len(buildLog)))
	fmt.Fprint(w, buildLog[start:end])
}

func (f *fakeJenkins) counts() (logReads, maxInFlight int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logReads, f.maxInFlight
}

func runningList(numbers ...int) func(int) []fakeBuild {
	return func(int) []fakeBuild {
		var list []fakeBuild
		for _, n := range numbers {
			list = append(list, fakeBuild{Number: n, Building: true})
		}
		return list
	}
}

func runSwarm(t *testing.T, f *fakeJenkins, workers int) (failed int, out string, s *swarm, err error) {
	t.Helper()
	cfg := config{BaseURL: f.srv.URL, Job: "go-test-poc", User: "u", Token: "t", Interval: 5 * time.Millisecond}
	var buf bytes.Buffer
	s = newSwarm(f.srv.Client(), cfg, workers, true, &buf)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	failed, err = s.run(ctx)
	if ctx.Err() != nil {
		t.Fatalf("the run did not stop in time:\n%s", buf.String())
	}
	return failed, buf.String(), s, err
}

// The main point of the pool: with 2 workers, Jenkins never sees more than 2 log reads
// at the same moment, even with 6 builds. And the work is still really done in parallel.
func TestSwarmLimitsRequestsInFlight(t *testing.T) {
	f := newFakeJenkins(t, fakeOpts{delay: 40 * time.Millisecond, list: runningList(1, 2, 3, 4, 5, 6)})

	failed, out, s, err := runSwarm(t, f, 2)
	if err != nil {
		t.Fatal(err)
	}
	if failed != 6 { // one failed test in each of the 6 builds
		t.Fatalf("failed = %d, want 6\n%s", failed, out)
	}
	if got := strings.Count(out, "finished: total=2 pass=1 fail=1 skip=0 running=0"); got != 6 {
		t.Fatalf("%d builds finished with the right counts, want 6\n%s", got, out)
	}

	reads, maxInFlight := f.counts()
	if maxInFlight > 2 {
		t.Errorf("Jenkins saw %d log reads at the same moment, the limit is 2", maxInFlight)
	}
	if maxInFlight < 2 {
		t.Errorf("only %d log read at a time: the workers did not run in parallel", maxInFlight)
	}
	if reads != 18 { // 6 builds x 3 reads
		t.Errorf("log reads = %d, want 18", reads)
	}

	// The numbers in the summary must match what Jenkins really saw.
	var sum bytes.Buffer
	s.printSummary(&sum)
	for _, want := range []string{"workers: 2", "builds watched: 6", "log reads: 18", "most log reads at the same moment: 2"} {
		if !strings.Contains(sum.String(), want) {
			t.Errorf("summary is missing %q:\n%s", want, sum.String())
		}
	}
}

func TestSwarmWithOneWorkerReadsOneAtATime(t *testing.T) {
	f := newFakeJenkins(t, fakeOpts{delay: 20 * time.Millisecond, list: runningList(1, 2, 3)})

	failed, out, _, err := runSwarm(t, f, 1)
	if err != nil || failed != 3 {
		t.Fatalf("failed = %d, err = %v\n%s", failed, err, out)
	}
	if _, maxInFlight := f.counts(); maxInFlight != 1 {
		t.Errorf("max log reads at the same moment = %d, want 1", maxInFlight)
	}
}

// A build that starts while we are watching is found by the next look at the builds list.
func TestSwarmPicksUpNewBuilds(t *testing.T) {
	f := newFakeJenkins(t, fakeOpts{
		list: func(call int) []fakeBuild {
			if call < 2 {
				return []fakeBuild{{Number: 1, Building: true}}
			}
			return []fakeBuild{{Number: 1, Building: true}, {Number: 2, Building: true}}
		},
		// Build 1 stays open until build 2 is listed, so the run cannot end too early.
		hold: func(build, listCalls int) bool { return build == 1 && listCalls < 2 },
	})

	failed, out, _, err := runSwarm(t, f, 2)
	if err != nil || failed != 2 {
		t.Fatalf("failed = %d, err = %v\n%s", failed, err, out)
	}
	for _, want := range []string{"#1  watching", "#2  watching", "#1  finished", "#2  finished"} {
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
}

func TestSwarmIgnoresBuildsThatAreNotRunning(t *testing.T) {
	f := newFakeJenkins(t, fakeOpts{list: func(int) []fakeBuild {
		return []fakeBuild{{Number: 4, Building: true}, {Number: 3, Building: false}}
	}})

	_, out, _, err := runSwarm(t, f, 2)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.requested[3] != 0 {
		t.Errorf("a finished build was read %d times", f.requested[3])
	}
	if f.requested[4] == 0 {
		t.Errorf("the running build was never read:\n%s", out)
	}
}

// One deleted build must not stop the other builds.
func TestSwarmDropsOnlyTheMissingBuild(t *testing.T) {
	f := newFakeJenkins(t, fakeOpts{
		list: runningList(5, 6),
		status: func(build int) int {
			if build == 5 {
				return http.StatusNotFound
			}
			return 0
		},
	})

	failed, out, _, err := runSwarm(t, f, 2)
	if err != nil {
		t.Fatalf("a missing build must not stop the run: %v", err)
	}
	if failed != 1 || !strings.Contains(out, "#6  finished") || !strings.Contains(out, "#5  error") {
		t.Fatalf("failed = %d\n%s", failed, out)
	}
}

// A wrong login fails for every build, so the whole run stops with a clear error.
func TestSwarmStopsOnWrongLogin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	cfg := config{BaseURL: srv.URL, Job: "go-test-poc", User: "x", Token: "y", Interval: 5 * time.Millisecond}
	s := newSwarm(srv.Client(), cfg, 2, false, &bytes.Buffer{})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.run(ctx)
	if ctx.Err() != nil {
		t.Fatal("the run did not stop")
	}
	if err == nil || !strings.Contains(err.Error(), "rejected the login") {
		t.Fatalf("err = %v, want a login error", err)
	}
}

// Ctrl+C: when the caller cancels, the run stops and is not an error.
func TestSwarmStopsWhenCancelled(t *testing.T) {
	f := newFakeJenkins(t, fakeOpts{list: runningList()}) // nothing ever runs
	cfg := config{BaseURL: f.srv.URL, Job: "go-test-poc", User: "u", Token: "t", Interval: 5 * time.Millisecond}
	s := newSwarm(f.srv.Client(), cfg, 2, false, &bytes.Buffer{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.run(ctx)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not stop after cancel")
	}
}

func TestSchedulerTickStaysInRange(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		time.Millisecond:       time.Millisecond,
		400 * time.Millisecond: 100 * time.Millisecond,
		2 * time.Second:        250 * time.Millisecond,
	} {
		if got := schedulerTick(in); got != want {
			t.Errorf("schedulerTick(%s) = %s, want %s", in, got, want)
		}
	}
}
