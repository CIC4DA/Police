package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

// noModelEnv clears the model settings a developer may have in their shell, so
// only what a test sets counts.
func noModelEnv(t *testing.T) {
	t.Setenv("POLICE_MODEL_URL", "")
	t.Setenv("POLICE_MODEL", "")
	t.Setenv("POLICE_MODEL_API_KEY", "")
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
	for _, want := range []string{"Usage: git diff main | police review", "POLICE_MODEL_URL", "-model-url", "-format"} {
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
