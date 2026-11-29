// rp-report reads `go test -json` from its input and reports every test to ReportPortal
// while the tests are still running.
//
// It is a small replacement for `goRP report test2json`. It fixes two gaps we found in goRP:
//   - skipped tests are reported as SKIPPED (goRP leaves them running forever)
//   - the launch ends as FAILED when a test failed (goRP always ends it as PASSED)
//
// Usage:
//
//	go test -json ./... | rp-report -host http://localhost:8090 -launch "my run"
//
// Settings (flags or environment variables):
//
//	-host      or GORP_HOST      ReportPortal address
//	-project   or GORP_PROJECT   ReportPortal project name
//	GORP_API_KEY                 API key (only from the environment, so it is not in the process list)
//
// Exit code: 0 = all tests passed, 1 = a test or package failed, 2 = bad settings.
// A problem while talking to ReportPortal is only a warning. It never stops the tests.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/reportportal/goRP/v5/pkg/gorp"
	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// Show this many warnings, then stay quiet. Otherwise a down server would flood the log.
const maxWarnings = 5

type attrFlag []string

func (a *attrFlag) String() string     { return strings.Join(*a, ",") }
func (a *attrFlag) Set(v string) error { *a = append(*a, v); return nil }

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func realMain(args []string, in io.Reader, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("rp-report", flag.ContinueOnError)
	fs.SetOutput(errOut)
	host := fs.String("host", os.Getenv("GORP_HOST"), "ReportPortal address, for example http://localhost:8090")
	project := fs.String("project", os.Getenv("GORP_PROJECT"), "ReportPortal project name")
	launch := fs.String("launch", "go test", "launch name")
	quiet := fs.Bool("quiet", false, "do not print the test output")
	var attrs attrFlag
	fs.Var(&attrs, "attr", "launch attribute, 'key:value' (can be used many times)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	apiKey := os.Getenv("GORP_API_KEY")
	var missing []string
	if *host == "" {
		missing = append(missing, "-host (or GORP_HOST)")
	}
	if *project == "" {
		missing = append(missing, "-project (or GORP_PROJECT)")
	}
	if apiKey == "" {
		missing = append(missing, "GORP_API_KEY")
	}
	if len(missing) > 0 {
		fmt.Fprintf(errOut, "rp-report: missing settings: %s\n", strings.Join(missing, ", "))
		return 2
	}

	ctx := context.Background()
	client := gorp.NewReportingClient(*host, *project, gorp.WithApiKeyAuth(ctx, apiKey))
	rep := newReporter(ctx, client, *launch, parseAttrs(attrs))

	if err := process(in, out, errOut, rep, *quiet); err != nil {
		fmt.Fprintf(errOut, "rp-report: reading input: %v\n", err)
		return 2
	}
	if rep.Failed() {
		return 1
	}
	return 0
}

func parseAttrs(list []string) []openapi.ItemAttributesRQ {
	out := make([]openapi.ItemAttributesRQ, 0, len(list))
	for _, a := range list {
		rq := openapi.ItemAttributesRQ{System: openapi.PtrBool(false)}
		if key, value, ok := strings.Cut(a, ":"); ok {
			rq.SetKey(key)
			rq.SetValue(value)
		} else {
			rq.SetValue(a)
		}
		out = append(out, rq)
	}
	return out
}

// process reads the input line by line and reports each event right away.
// It always reads to the end, even if ReportPortal fails, so `go test` is never blocked.
func process(in io.Reader, out, warn io.Writer, rep *reporter, quiet bool) error {
	warnings := 0
	report := func(err error) {
		if err == nil {
			return
		}
		warnings++
		switch {
		case warnings <= maxWarnings:
			fmt.Fprintf(warn, "rp-report: warning: %v\n", err)
		case warnings == maxWarnings+1:
			fmt.Fprintln(warn, "rp-report: more warnings are hidden")
		}
	}

	// A Reader (not a Scanner), because one line of test output can be very long.
	br := bufio.NewReader(in)
	for {
		line, readErr := br.ReadString('\n')
		if line != "" {
			var ev testEvent
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "{") && json.Unmarshal([]byte(trimmed), &ev) == nil && ev.Action != "" {
				if ev.Action == "output" && !quiet {
					fmt.Fprint(out, ev.Output)
				}
				report(rep.handle(ev))
			} else {
				// Not a test event (for example a build message). Show it as it is.
				fmt.Fprint(out, line)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			report(rep.finish())
			return readErr
		}
	}
	report(rep.finish())
	return nil
}
