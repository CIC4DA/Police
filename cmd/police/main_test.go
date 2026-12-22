// Tests live in files ending in _test.go. "go build" ignores them;
// "go test" compiles and runs them.
//
// This file is in package main too (not main_test), so it can call the
// unexported (lowercase) run function directly.
package main

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// TestRun is a table-driven test: each row of the tests slice is one case, and
// a single loop runs them all. Adding a case is one more row, not another
// function. This is the most common test style in Go.
//
// Any function named TestXxx(t *testing.T) in a _test.go file is a test.
func TestRun(t *testing.T) {
	tests := []struct {
		name          string   // shown in test output; also used to run one case
		args          []string // what the user typed after "police"
		wantOut       string   // exact stdout, used when wantOutPrefix is empty
		wantOutPrefix string   // expected start of stdout, for long text like usage
		wantUsageErr  bool     // run must return an error wrapping errUsage
		errContains   string   // text the error message must contain
		errOutHas     string   // text stderr must contain ("" checks nothing)
	}{
		// Happy paths.
		{name: "version", args: []string{"version"}, wantOut: "police dev\n"},
		{name: "help", args: []string{"help"}, wantOutPrefix: "Usage: police"},
		{name: "short help flag", args: []string{"-h"}, wantOutPrefix: "Usage: police"},
		{name: "long help flag", args: []string{"--help"}, wantOutPrefix: "Usage: police"},
		{name: "version help", args: []string{"version", "-h"}, errOutHas: "Usage: police version"},

		// Usage errors: each must wrap errUsage so main exits with code 2.
		{name: "no args", args: nil, wantUsageErr: true, errContains: "invalid usage: no command given", errOutHas: "Usage: police"},
		{name: "unknown command", args: []string{"foo"}, wantUsageErr: true, errContains: `unknown command "foo"`},
		{name: "version extra arg", args: []string{"version", "extra"}, wantUsageErr: true, errContains: "takes no arguments"},
		{name: "version unknown flag", args: []string{"version", "--bogus"}, wantUsageErr: true, errOutHas: "flag provided but not defined"},
	}

	for _, tt := range tests {
		// t.Run starts a subtest named after the case. Run just one with:
		//   go test ./cmd/police -run "TestRun/unknown_command"
		// (spaces in names become underscores).
		//
		// Since Go 1.22 each loop iteration gets its own tt, so using it
		// inside this function literal is safe.
		t.Run(tt.name, func(t *testing.T) {
			// bytes.Buffer satisfies io.Writer, so run can write into it like
			// a terminal, and the test reads back what was written.
			var stdout, stderr bytes.Buffer
			err := run(t.Context(), tt.args, strings.NewReader(""), &stdout, &stderr)

			// 1. Check the returned error.
			// t.Fatalf stops this subtest at once; use it when carrying on
			// makes no sense (for example err is nil but we call err.Error()).
			if tt.wantUsageErr {
				if !errors.Is(err, errUsage) {
					t.Fatalf("err = %v, want an error wrapping errUsage", err)
				}
				if !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("err = %q, want it to contain %q", err, tt.errContains)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// 2. Check stdout. t.Errorf records a failure but keeps going, so
			// one run reports every problem in this case.
			// %q quotes strings, which makes stray newlines and spaces visible.
			got := stdout.String()
			if tt.wantOutPrefix != "" {
				if !strings.HasPrefix(got, tt.wantOutPrefix) {
					t.Errorf("stdout = %q, want prefix %q", got, tt.wantOutPrefix)
				}
			} else if got != tt.wantOut {
				t.Errorf("stdout = %q, want %q", got, tt.wantOut)
			}

			// 3. Check stderr. strings.Contains(s, "") is always true, so an
			// empty errOutHas checks nothing.
			if !strings.Contains(stderr.String(), tt.errOutHas) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.errOutHas)
			}
		})
	}
}

// TestStopSignals checks that a CI runner's SIGTERM, not just Ctrl-C, cancels
// the review, so a job that is stopped still prints what was found so far.
func TestStopSignals(t *testing.T) {
	for _, want := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		if !slices.Contains(stopSignals, want) {
			t.Errorf("stopSignals = %v, want it to contain %v", stopSignals, want)
		}
	}
}
