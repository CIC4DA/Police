package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// oneFile is a diff of one Go file; line 2 is added, lines 1 and 3 are context.
const oneFile = "diff --git a/a.go b/a.go\n" +
	"--- a/a.go\n" +
	"+++ b/a.go\n" +
	"@@ -1,2 +1,3 @@\n" +
	" package a\n" +
	"+var x = f()\n" +
	" func f() int { return 1 }\n"

// finding is the model's reply in every test that wants one finding: on line 2,
// which oneFile shows.
const finding = `{"findings": [{"line": 2, "severity": "high", "category": "bug",
	"title": "Called at package init", "explanation": "f runs before main.", "confidence": 0.9}]}`

// fakeModel starts an OpenAI-compatible server that answers every chat request
// with reply, and returns its base URL. It fails the test if a request isn't
// for model "m" in JSON mode.
func fakeModel(t *testing.T, reply string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model          string `json:"model"`
			ResponseFormat *struct {
				Type string `json:"type"`
			} `json:"response_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "m" || req.ResponseFormat == nil {
			t.Errorf("request for model %q, response_format %v, err %v; want model m in JSON mode", req.Model, req.ResponseFormat, err)
		}
		content, _ := json.Marshal(reply)
		io.WriteString(w, `{"choices": [{"message": {"content": `+string(content)+`}, "finish_reason": "stop"}],`+
			` "usage": {"prompt_tokens": 50, "completion_tokens": 20}}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

// noModelEnv clears the model, time limit, CA bundle and GitLab settings a
// developer's shell or a CI job may have, so only what a test sets counts.
func noModelEnv(t *testing.T) {
	t.Setenv("POLICE_MODEL_URL", "")
	t.Setenv("POLICE_MODEL", "")
	t.Setenv("POLICE_MODEL_API_KEY", "")
	t.Setenv("POLICE_TIMEOUT", "")
	t.Setenv("POLICE_CA_BUNDLE", "")
	t.Setenv("POLICE_GITLAB_URL", "")
	t.Setenv("POLICE_GITLAB_TOKEN", "")
	t.Setenv("CI_SERVER_URL", "") // GitLab CI sets it in every job
}

// slowModel starts a model server that answers its first requests with replies,
// in order, and holds every later one open until the client hangs up.
func slowModel(t *testing.T, replies ...string) string {
	t.Helper()
	var n atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server watches for the client hanging up only once the body is read.
		io.Copy(io.Discard, r.Body)
		if i := int(n.Add(1)) - 1; i < len(replies) {
			writeReply(w, replies[i])
			return
		}
		select {
		case <-r.Context().Done():
		case <-release: // so Close can't hang on a request the client never dropped
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // cleanups run last first, so before Close
	return srv.URL + "/v1"
}

// delayedModel starts a model server that answers every request with reply
// after delay, unless the client hangs up first.
func delayedModel(t *testing.T, delay time.Duration, reply string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // as in slowModel, to notice the client hanging up
		select {
		case <-time.After(delay):
			writeReply(w, reply)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

// writeReply writes a chat completion whose message is reply.
func writeReply(w io.Writer, reply string) {
	content, _ := json.Marshal(reply)
	io.WriteString(w, `{"choices": [{"message": {"content": `+string(content)+`}, "finish_reason": "stop"}]}`)
}

// guardCtx returns a context that ends well after the time limits under test,
// so a limit that is ignored fails the test in seconds instead of hanging it.
func guardCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// writeDiff writes diff to a file in a temporary directory and returns its path.
func writeDiff(t *testing.T, diff string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "change.diff")
	if err := os.WriteFile(path, []byte(diff), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// runCmd runs police with args and stdin, and returns stdout, stderr and the error.
func runCmd(t *testing.T, ctx context.Context, stdin string, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := run(ctx, args, strings.NewReader(stdin), &stdout, &stderr)
	return stdout.String(), stderr.String(), err
}

func TestReviewText(t *testing.T) {
	noModelEnv(t)
	url := fakeModel(t, finding)

	stdout, stderr, err := runCmd(t, t.Context(), oneFile, "review", "--model-url", url, "--model", "m")
	if err != nil {
		t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
	}
	const want = "a.go:2: high: Called at package init (bug, confidence 0.9)\n" +
		"    f runs before main.\n" +
		"\n" +
		"1 finding in 1 file: 1 high.\n"
	if stdout != want {
		t.Errorf("stdout:\n%s\nwant:\n%s", stdout, want)
	}
	// Progress goes to stderr, without a time, and debug lines stay out.
	if wantLog := "level=INFO msg=reviewing file=a.go files=1/1 part=1/1\n"; stderr != wantLog {
		t.Errorf("stderr = %q, want %q", stderr, wantLog)
	}
}

func TestReviewEnvAndJSON(t *testing.T) {
	noModelEnv(t)
	t.Setenv("POLICE_MODEL_URL", fakeModel(t, finding))
	t.Setenv("POLICE_MODEL", "m")

	stdout, _, err := runCmd(t, t.Context(), oneFile, "review", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Findings []struct {
			File string `json:"file"`
			Line int    `json:"line"`
		} `json:"findings"`
		Skipped []any `json:"skipped"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if len(got.Findings) != 1 || got.Findings[0].File != "a.go" || got.Findings[0].Line != 2 || got.Skipped == nil {
		t.Errorf("got %+v, want one finding at a.go:2 and an empty skipped list", got)
	}
}

func TestReviewFlagsBeatEnv(t *testing.T) {
	noModelEnv(t)
	// The environment names a server that isn't there and a model the fake
	// rejects; the flags must win over both.
	t.Setenv("POLICE_MODEL_URL", "http://127.0.0.1:1/v1")
	t.Setenv("POLICE_MODEL", "not-m")

	_, stderr, err := runCmd(t, t.Context(), oneFile, "review", "--model-url", fakeModel(t, finding), "--model", "m")
	if err != nil {
		t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
	}
}

func TestReviewFileAndVerbose(t *testing.T) {
	noModelEnv(t)
	path := filepath.Join(t.TempDir(), "change.diff")
	if err := os.WriteFile(path, []byte(oneFile), 0o644); err != nil {
		t.Fatal(err)
	}
	// A finding on line 9, which the diff doesn't show, is dropped; --verbose says why.
	reply := `{"findings": [{"line": 9, "severity": "low", "title": "Off the diff"}]}`

	stdout, stderr, err := runCmd(t, t.Context(), "stdin is not read", "review",
		"--file", path, "--model-url", fakeModel(t, reply), "--model", "m", "--verbose")
	if err != nil {
		t.Fatal(err)
	}
	if stdout != "No findings.\n" {
		t.Errorf("stdout = %q, want %q", stdout, "No findings.\n")
	}
	for _, want := range []string{
		"level=DEBUG msg=\"finding dropped or moved\" file=a.go note=\"line 9 is not an added or context line",
		"level=DEBUG msg=\"reply read\" file=a.go findings=0 prompt_tokens=50 reply_tokens=20",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr has no %q:\n%s", want, stderr)
		}
	}
}

// TestReviewTests checks that a test file is skipped, and reviewed with --tests.
func TestReviewTests(t *testing.T) {
	noModelEnv(t)
	url := fakeModel(t, finding)
	testFile := strings.ReplaceAll(oneFile, "a.go", "a_test.go")

	stdout, _, err := runCmd(t, t.Context(), testFile, "review", "--model-url", url, "--model", "m")
	if want := "Not reviewed:\n  a_test.go: test file\n\nNo findings. 1 skipped.\n"; err != nil || stdout != want {
		t.Errorf("without --tests: stdout = %q, err = %v; want %q", stdout, err, want)
	}

	stdout, _, err = runCmd(t, t.Context(), testFile, "review", "--model-url", url, "--model", "m", "--tests")
	if !strings.HasPrefix(stdout, "a_test.go:2: high: Called at package init") || err != nil {
		t.Errorf("with --tests: stdout = %q, err = %v; want the finding on a_test.go:2", stdout, err)
	}
}

func TestReviewEmptyDiff(t *testing.T) {
	noModelEnv(t)
	stdout, stderr, err := runCmd(t, t.Context(), "", "review", "--model-url", "http://127.0.0.1:1/v1", "--model", "m")
	if err != nil {
		t.Fatal(err)
	}
	if stdout != "No findings.\n" || !strings.Contains(stderr, "the diff is empty") {
		t.Errorf("stdout %q, stderr %q; want No findings. and a warning", stdout, stderr)
	}
}

// TestReviewModelError checks that a failed model call ends the run with an
// error, after writing what was found before it.
func TestReviewModelError(t *testing.T) {
	noModelEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 400 isn't retried, so the test doesn't wait for backoff.
		http.Error(w, `{"error": {"message": "model m not found"}}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	stdout, _, err := runCmd(t, t.Context(), oneFile, "review", "--model-url", srv.URL+"/v1", "--model", "m")
	if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), "model m not found") {
		t.Errorf("err = %v, want the server's message and not a usage error", err)
	}
	if stdout != "No findings.\n" {
		t.Errorf("stdout = %q, want the (empty) result written anyway", stdout)
	}
}

func TestReviewCanceled(t *testing.T) {
	noModelEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // as if Ctrl-C came before the first model call

	_, _, err := runCmd(t, ctx, oneFile, "review", "--model-url", fakeModel(t, finding), "--model", "m")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// TestReviewTimeout checks that the time limit stops a review the model never
// answers with exit code 1, not 2, and that the result so far is still written.
func TestReviewTimeout(t *testing.T) {
	tests := []struct {
		name   string
		args   []string // after "review"
		env    string   // POLICE_TIMEOUT
		json   bool     // stdout is JSON, not text
		errHas string
	}{
		{name: "flag", args: []string{"--timeout", "50ms"}, errHas: "the --timeout of 50ms ran out"},
		{name: "environment", env: "50ms", errHas: "the --timeout of 50ms ran out"},
		{name: "flag beats environment", args: []string{"--timeout", "50ms"}, env: "1h", errHas: "the --timeout of 50ms ran out"},
		{name: "json", args: []string{"--timeout", "50ms", "--format", "json"}, json: true, errHas: "the --timeout of 50ms ran out"},
		// It may run out before the request is even sent.
		{name: "1ns", env: "1ns", errHas: "the --timeout of 1ns ran out"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noModelEnv(t)
			t.Setenv("POLICE_MODEL_URL", slowModel(t))
			t.Setenv("POLICE_MODEL", "m")
			t.Setenv("POLICE_TIMEOUT", tt.env)

			start := time.Now()
			args := append([]string{"review", "--file", writeDiff(t, oneFile)}, tt.args...)
			stdout, stderr, err := runCmd(t, guardCtx(t), "", args...)
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("run took %v; the limit should have stopped it long before", took)
			}

			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded\nstderr:\n%s", err, stderr)
			}
			if errors.Is(err, errUsage) {
				t.Errorf("err = %v wraps errUsage; want exit code 1, not 2", err)
			}
			if !strings.Contains(err.Error(), tt.errHas) {
				t.Errorf("err = %v, want it to contain %q", err, tt.errHas)
			}
			if tt.json {
				var got struct {
					Findings []any `json:"findings"`
				}
				if err := json.Unmarshal([]byte(stdout), &got); err != nil || got.Findings == nil || len(got.Findings) != 0 {
					t.Errorf("stdout = %q (err %v), want JSON with an empty findings list", stdout, err)
				}
			} else if stdout != "No findings.\n" {
				t.Errorf("stdout = %q, want the (empty) result written anyway", stdout)
			}
		})
	}
}

// TestReviewTimeoutKeepsFindings checks that findings from the files reviewed
// before the time limit ran out are still printed.
func TestReviewTimeoutKeepsFindings(t *testing.T) {
	noModelEnv(t)
	t.Setenv("POLICE_MODEL_URL", slowModel(t, finding)) // answers for a.go, then hangs on b.go
	t.Setenv("POLICE_MODEL", "m")
	twoFiles := oneFile + strings.ReplaceAll(oneFile, "a.go", "b.go")

	// The limit only has to outlast the first reply; the guard is well past it.
	stdout, _, err := runCmd(t, guardCtx(t), "", "review", "--timeout", "1s", "--file", writeDiff(t, twoFiles))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "the --timeout of 1s ran out") {
		t.Errorf("err = %v, want the time limit to have run out", err)
	}
	if want := "a.go:2: high: Called at package init"; !strings.HasPrefix(stdout, want) {
		t.Errorf("stdout = %q, want it to start with the finding on a.go:2", stdout)
	}
}

// TestReviewNoTimeLimit checks the settings that leave a review unlimited. Where
// the environment sets 50ms, the model takes 300ms, so passing shows the flag won.
func TestReviewNoTimeLimit(t *testing.T) {
	tests := []struct {
		name string
		args []string // after the model flags
		env  string   // POLICE_TIMEOUT
		slow bool     // the model takes 300ms to answer
	}{
		{name: "not set"},
		{name: "environment 0", env: "0"},
		{name: "flag 0 beats environment", args: []string{"--timeout", "0"}, env: "50ms", slow: true},
		{name: "flag 0s beats environment", args: []string{"--timeout", "0s"}, env: "50ms", slow: true},
		{name: "flag beats environment", args: []string{"--timeout", "1m"}, env: "50ms", slow: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noModelEnv(t)
			t.Setenv("POLICE_TIMEOUT", tt.env)
			var url string
			if tt.slow {
				url = delayedModel(t, 300*time.Millisecond, finding)
			} else {
				url = fakeModel(t, finding)
			}

			args := append([]string{"review", "--model-url", url, "--model", "m"}, tt.args...)
			stdout, stderr, err := runCmd(t, t.Context(), oneFile, args...)
			if err != nil {
				t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
			}
			if want := "a.go:2: high: Called at package init"; !strings.HasPrefix(stdout, want) {
				t.Errorf("stdout = %q, want it to start with the finding on a.go:2", stdout)
			}
		})
	}
}

// TestReviewBadTimeout checks that a time limit that isn't a duration of zero
// or more is a usage error that quotes the value, from the flag or the environment.
func TestReviewBadTimeout(t *testing.T) {
	tests := []struct {
		name  string
		args  []string // after the model flags
		env   string   // POLICE_TIMEOUT
		value string   // the bad value, which the error must quote
	}{
		{name: "not a duration", args: []string{"--timeout", "abc"}, value: "abc"},
		{name: "no unit", args: []string{"--timeout", "25"}, value: "25"},
		{name: "negative", args: []string{"--timeout", "-1s"}, value: "-1s"},
		{name: "environment", env: "abc", value: "abc"},
		{name: "negative environment", env: "-5m", value: "-5m"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noModelEnv(t)
			t.Setenv("POLICE_TIMEOUT", tt.env)

			// Nothing listens on port 1, so reaching the model would fail fast.
			args := append([]string{"review", "--model-url", "http://127.0.0.1:1/v1", "--model", "m"}, tt.args...)
			stdout, _, err := runCmd(t, t.Context(), oneFile, args...)
			if !errors.Is(err, errUsage) {
				t.Fatalf("err = %v, want an error wrapping errUsage", err)
			}
			if want := fmt.Sprintf("--timeout must be a duration such as 25m, got %q", tt.value); !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want it to contain %q", err, want)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing for a usage error", stdout)
			}
		})
	}
}

// TestReviewCanceledWithTimeout checks that Ctrl-C during a review with a time
// limit is reported as a cancel, not as the limit running out.
func TestReviewCanceledWithTimeout(t *testing.T) {
	noModelEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _, err := runCmd(t, ctx, oneFile, "review", "--model-url", fakeModel(t, finding), "--model", "m", "--timeout", "1m")
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "ran out") {
		t.Errorf("err = %v, want context.Canceled and nothing about the time limit", err)
	}
}

// TestReviewParentDeadline checks that a deadline the caller set is not reported
// as the --timeout running out, with or without a longer --timeout.
func TestReviewParentDeadline(t *testing.T) {
	tests := []struct {
		name string
		args []string // after the model flags
	}{
		{name: "no limit"},
		{name: "longer limit", args: []string{"--timeout", "1m"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noModelEnv(t)
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()

			args := append([]string{"review", "--model-url", slowModel(t), "--model", "m"}, tt.args...)
			stdout, _, err := runCmd(t, ctx, oneFile, args...)
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errUsage) {
				t.Fatalf("err = %v, want context.DeadlineExceeded and not a usage error", err)
			}
			if strings.Contains(err.Error(), "ran out") {
				t.Errorf("err = %v, want nothing about --timeout: the caller's deadline ended the review", err)
			}
			if stdout != "No findings.\n" {
				t.Errorf("stdout = %q, want the (empty) result written anyway", stdout)
			}
		})
	}
}

func TestReviewErrors(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		stdin     string
		usage     bool   // the error must wrap errUsage (exit code 2)
		errHas    string // part of the error message
		stderrHas string
	}{
		{name: "no model", args: nil, usage: true, errHas: "no model: set --model-url and --model"},
		{name: "no model name", args: []string{"--model-url", "http://x/v1"}, usage: true, errHas: "no model: set --model-url and --model"},
		{name: "bad URL", args: []string{"--model-url", "localhost:11434/v1", "--model", "m"}, usage: true, errHas: "must start with http://"},
		{name: "bad format", args: []string{"--format", "xml"}, usage: true, errHas: `--format must be text or json, got "xml"`},
		{name: "extra argument", args: []string{"a.diff"}, usage: true, errHas: `takes no arguments, got ["a.diff"]`},
		{name: "unknown flag", args: []string{"--bogus"}, usage: true, stderrHas: "flag provided but not defined: -bogus"},
		{name: "missing file", args: []string{"--file", "no-such.diff", "--model-url", "http://x/v1", "--model", "m"}, errHas: "no-such.diff"},
		{name: "not a diff", args: []string{"--model-url", "http://x/v1", "--model", "m"}, stdin: "diff --git a/x b/x\n@@ nonsense\n", errHas: "reading the diff"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noModelEnv(t)
			_, stderr, err := runCmd(t, t.Context(), tt.stdin, append([]string{"review"}, tt.args...)...)
			if err == nil {
				t.Fatal("no error")
			}
			if errors.Is(err, errUsage) != tt.usage {
				t.Errorf("err = %v; wraps errUsage: %v, want %v", err, errors.Is(err, errUsage), tt.usage)
			}
			if !strings.Contains(err.Error(), tt.errHas) {
				t.Errorf("err = %v, want it to contain %q", err, tt.errHas)
			}
			if !strings.Contains(stderr, tt.stderrHas) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tt.stderrHas)
			}
		})
	}
}

func TestReviewHelp(t *testing.T) {
	stdout, stderr, err := runCmd(t, t.Context(), "", "review", "-h")
	if err != nil || stdout != "" {
		t.Fatalf("err %v, stdout %q; want neither", err, stdout)
	}
	for _, want := range []string{"Usage: git diff main | police review", "POLICE_MODEL_URL", "-model-url", "-format", "-timeout", "POLICE_TIMEOUT"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("help has no %q:\n%s", want, stderr)
		}
	}
}

func TestIsCharDevice(t *testing.T) {
	devNull, err := os.Open(os.DevNull) // a character device, like a terminal
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	regular, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer regular.Close()

	if !isCharDevice(devNull) {
		t.Errorf("%s: not a character device", os.DevNull)
	}
	if isCharDevice(regular) || isCharDevice(strings.NewReader("")) {
		t.Error("a regular file or a strings.Reader counted as a character device")
	}
}

// TestReviewTerminalStdin checks that police review with nothing piped in
// stops at once, instead of waiting for someone to type a diff.
func TestReviewTerminalStdin(t *testing.T) {
	noModelEnv(t)
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()

	var stdout, stderr bytes.Buffer
	err = run(t.Context(), []string{"review", "--model-url", "http://x/v1", "--model", "m"}, devNull, &stdout, &stderr)
	if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), "no diff: pipe one in") {
		t.Errorf("err = %v, want a usage error about piping a diff in", err)
	}
}
