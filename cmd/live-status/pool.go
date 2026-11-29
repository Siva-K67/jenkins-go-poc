package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"sync"
	"time"
)

// How many of the newest builds we look at when we search for running builds.
const recentBuilds = 50

// After this many failed reads in a row, we stop watching that build.
// (Each read already tries 3 times, see getRetry.)
const maxReadFailures = 3

// buildWatch is the state of one build that the pool is following.
type buildWatch struct {
	build  int
	offset int       // where to continue reading the log
	tr     *tracker  // the test statuses found so far
	next   time.Time // the earliest time of the next read
	busy   bool      // a worker is reading it right now
	done   bool      // the log is complete, or we gave up on this build
	fails  int       // failed reads in a row
}

// poolStats are the numbers that show how much load we put on Jenkins.
type poolStats struct {
	logReads     int // requests for log text
	listCalls    int // requests that list the running builds
	errors       int
	totalLatency time.Duration
	maxLatency   time.Duration
	inFlight     int // log reads running right now
	maxInFlight  int // the highest number of log reads that ran at the same moment
}

// swarm follows many builds of one job at the same time.
//
// A scheduler hands out "read this build once" tasks to a fixed number of workers.
// So Jenkins never gets more than `workers` log requests at the same moment, and every
// build still gets its turn. If there are more builds than workers, each build is read
// a little later, so its status is a little older. That is the price of the limit.
type swarm struct {
	client    *http.Client
	cfg       config
	workers   int
	untilIdle bool
	out       io.Writer

	mu      sync.Mutex
	watches map[int]*buildWatch
	stats   poolStats
	started time.Time
	ended   time.Time
	fatal   error
	cancel  context.CancelFunc
}

func newSwarm(client *http.Client, cfg config, workers int, untilIdle bool, out io.Writer) *swarm {
	return &swarm{
		client:    client,
		cfg:       cfg,
		workers:   workers,
		untilIdle: untilIdle,
		out:       out,
		watches:   map[int]*buildWatch{},
	}
}

// runAll is what `live-status -all` does. It returns the exit code.
func runAll(client *http.Client, cfg config, workers int, untilIdle bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	s := newSwarm(client, cfg, workers, untilIdle, os.Stdout)
	fmt.Fprintf(os.Stdout, "Watching all running builds of %s with %d workers (Ctrl+C to stop)\n", cfg.Job, workers)
	failed, err := s.run(ctx)
	s.printSummary(os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// run follows the builds until ctx is cancelled, or (with untilIdle) until all builds
// that were seen have finished. It returns how many tests failed.
func (s *swarm) run(ctx context.Context) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	s.mu.Lock()
	s.cancel = cancel
	s.started = time.Now()
	s.mu.Unlock()

	tasks := make(chan *buildWatch)
	var wg sync.WaitGroup
	for i := 0; i < s.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for w := range tasks {
				s.poll(w)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.discover(ctx)
	}()

	s.schedule(ctx, tasks)
	close(tasks)
	wg.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = time.Now()
	return s.failedTests(), s.fatal
}

// schedule hands out the builds that are due for a read. It is the only sender on tasks.
func (s *swarm) schedule(ctx context.Context, tasks chan<- *buildWatch) {
	ticker := time.NewTicker(schedulerTick(s.cfg.Interval))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// The send can wait for a free worker, so it must not happen while we hold the lock.
		for _, w := range s.due() {
			select {
			case tasks <- w:
			case <-ctx.Done():
				return
			}
		}
	}
}

func schedulerTick(interval time.Duration) time.Duration {
	tick := interval / 4
	if tick < time.Millisecond {
		tick = time.Millisecond
	}
	if tick > 250*time.Millisecond {
		tick = 250 * time.Millisecond
	}
	return tick
}

// due returns the builds that should be read now, and marks them busy.
func (s *swarm) due() []*buildWatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var list []*buildWatch
	for _, w := range s.watches {
		if !w.done && !w.busy && !now.Before(w.next) {
			w.busy = true
			list = append(list, w)
		}
	}
	// Oldest first, so the order does not depend on the map.
	sort.Slice(list, func(i, j int) bool { return list[i].build < list[j].build })
	return list
}

// poll is one worker task: read the next piece of one build's log.
func (s *swarm) poll(w *buildWatch) {
	s.mu.Lock()
	offset := w.offset
	s.stats.inFlight++
	if s.stats.inFlight > s.stats.maxInFlight {
		s.stats.maxInFlight = s.stats.inFlight
	}
	s.mu.Unlock()

	start := time.Now()
	piece, err := readLog(s.client, s.cfg, w.build, offset)
	took := time.Since(start)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats.inFlight--
	s.stats.logReads++
	s.stats.totalLatency += took
	if took > s.stats.maxLatency {
		s.stats.maxLatency = took
	}
	w.busy = false

	if err != nil {
		s.stats.errors++
		w.fails++
		fmt.Fprintf(s.out, "%s  #%d  error: %v\n", stamp(), w.build, err)
		var login loginError
		switch {
		case errors.As(err, &login):
			s.stop(err) // a wrong login will fail for every build
		case errors.As(err, new(fatalError)), w.fails >= maxReadFailures:
			w.done = true // for example the build was deleted: drop only this one
		default:
			w.next = time.Now().Add(s.cfg.Interval)
		}
		return
	}

	w.fails = 0
	for _, e := range w.tr.Feed(piece.text) {
		fmt.Fprintf(s.out, "%s  #%d  %-8s %s\n", stamp(), w.build, e.Status, e.Name)
	}
	w.offset = piece.next
	w.next = time.Now().Add(s.cfg.Interval)
	if !piece.more {
		w.done = true
		pass, fail, skip, running := countStatuses(w.tr)
		fmt.Fprintf(s.out, "%s  #%d  finished: total=%d pass=%d fail=%d skip=%d running=%d\n",
			stamp(), w.build, len(w.tr.Snapshot()), pass, fail, skip, running)
	}
}

// discover looks for running builds and adds the new ones. It makes one request per
// interval, however many builds there are.
func (s *swarm) discover(ctx context.Context) {
	lastWarning := ""
	for {
		numbers, err := runningBuilds(s.client, s.cfg)

		s.mu.Lock()
		s.stats.listCalls++
		if err != nil {
			s.stats.errors++
			var login loginError
			if errors.As(err, &login) || errors.As(err, new(fatalError)) {
				s.stop(err)
				s.mu.Unlock()
				return
			}
			if err.Error() != lastWarning { // say it once, not every interval
				fmt.Fprintf(s.out, "%s  warning: %v\n", stamp(), err)
				lastWarning = err.Error()
			}
		} else {
			lastWarning = ""
			for _, n := range numbers {
				if _, seen := s.watches[n]; !seen {
					s.watches[n] = &buildWatch{build: n, tr: newTracker(), next: time.Now()}
					fmt.Fprintf(s.out, "%s  #%d  watching\n", stamp(), n)
				}
			}
			if s.untilIdle && len(s.watches) > 0 && s.allDone() {
				s.cancel()
				s.mu.Unlock()
				return
			}
		}
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return
		case <-time.After(s.cfg.Interval):
		}
	}
}

// stop ends the whole run because of an error. The caller holds the lock.
func (s *swarm) stop(err error) {
	if s.fatal == nil {
		s.fatal = err
	}
	s.cancel()
}

// allDone says whether every build we know about is finished. The caller holds the lock.
func (s *swarm) allDone() bool {
	for _, w := range s.watches {
		if !w.done {
			return false
		}
	}
	return true
}

// failedTests counts the failed tests in all builds. The caller holds the lock.
func (s *swarm) failedTests() int {
	total := 0
	for _, w := range s.watches {
		_, fail, _, _ := countStatuses(w.tr)
		total += fail
	}
	return total
}

func countStatuses(tr *tracker) (pass, fail, skip, running int) {
	for _, e := range tr.Snapshot() {
		switch e.Status {
		case Pass:
			pass++
		case Fail:
			fail++
		case Skip:
			skip++
		case Running:
			running++
		}
	}
	return
}

// runningBuilds asks Jenkins which of the newest builds are still running.
func runningBuilds(client *http.Client, cfg config) ([]int, error) {
	tree := fmt.Sprintf("builds[number,building]{0,%d}", recentBuilds)
	resp, err := getRetry(client, cfg, "/job/"+cfg.Job+"/api/json?tree="+url.QueryEscape(tree))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var v struct {
		Builds []struct {
			Number   int  `json:"number"`
			Building bool `json:"building"`
		} `json:"builds"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return nil, fmt.Errorf("cannot read the list of builds: %w", err)
	}
	var numbers []int
	for _, b := range v.Builds {
		if b.Building {
			numbers = append(numbers, b.Number)
		}
	}
	sort.Ints(numbers)
	return numbers, nil
}

func stamp() string { return time.Now().Format("15:04:05") }

// printSummary shows how much load the run put on Jenkins.
func (s *swarm) printSummary(out io.Writer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started.IsZero() {
		return
	}
	end := s.ended
	if end.IsZero() {
		end = time.Now()
	}
	elapsed := end.Sub(s.started)

	var avg time.Duration
	if s.stats.logReads > 0 {
		avg = s.stats.totalLatency / time.Duration(s.stats.logReads)
	}
	requests := s.stats.logReads + s.stats.listCalls
	rate := 0.0
	if elapsed > 0 {
		rate = float64(requests) / elapsed.Seconds()
	}

	fmt.Fprintf(out, "\nPool summary\n")
	fmt.Fprintf(out, "  workers: %d, builds watched: %d, time: %s\n", s.workers, len(s.watches), elapsed.Round(time.Millisecond))
	fmt.Fprintf(out, "  log reads: %d (average %s, slowest %s), list calls: %d, errors: %d\n",
		s.stats.logReads, avg.Round(time.Millisecond), s.stats.maxLatency.Round(time.Millisecond), s.stats.listCalls, s.stats.errors)
	fmt.Fprintf(out, "  most log reads at the same moment: %d\n", s.stats.maxInFlight)
	fmt.Fprintf(out, "  requests to Jenkins per second: %.1f\n", rate)
}
