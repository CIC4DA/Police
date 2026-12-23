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
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CIC4DA/police/internal/gitlab/gitlabtest"
	"github.com/CIC4DA/police/internal/review"
)

// mrRefs are the commits every fake merge request's diff refers to.
var mrRefs = review.DiffRefs{
	BaseSHA:  strings.Repeat("a", 40),
	StartSHA: strings.Repeat("b", 40),
	HeadSHA:  "0123456789abcdef0123456789abcdef01234567",
}

// oneFileText is the text output for the finding on oneFile's line 2, the same
// in diff mode and in merge request mode.
const oneFileText = "a.go:2: high: Called at package init (bug, confidence 0.9)\n" +
	"    f runs before main.\n" +
	"\n" +
	"1 finding in 1 file: 1 high.\n"

// emptyJSON is the JSON output of a result with nothing in it.
const emptyJSON = "{\n  \"findings\": [],\n  \"skipped\": []\n}\n"

// secretToken is distinctive enough that finding it anywhere is a leak, and
// has no real token's prefix, so secret scanners leave it alone.
const secretToken = "tok-Q7pZ4xR2wK9mV3nL"

// fakeGitLab returns a fake GitLab holding project!iid, targeting main, whose
// diff is gitDiff.
func fakeGitLab(t *testing.T, project string, iid int, gitDiff string) *gitlabtest.Server {
	t.Helper()
	s := gitlabtest.New(t)
	s.AddMR(project, iid, gitlabtest.MR{
		Title:        "Add x",
		WebURL:       s.URL() + "/" + project + "/-/merge_requests/1",
		TargetBranch: "main",
		Refs:         mrRefs,
		Files:        gitlabtest.FilesFromGitDiff(gitDiff),
	})
	return s
}

// gitlabEnv points police at the fake GitLab s with its token, and at the
// model at modelURL, clearing anything else a shell or CI job may have set.
func gitlabEnv(t *testing.T, s *gitlabtest.Server, modelURL string) {
	t.Helper()
	noModelEnv(t)
	t.Setenv("POLICE_GITLAB_URL", s.URL())
	t.Setenv("POLICE_GITLAB_TOKEN", gitlabtest.Token)
	t.Setenv("POLICE_MODEL_URL", modelURL)
	t.Setenv("POLICE_MODEL", "m")
}

// unusedModel starts a model server that fails the test if it is asked anything.
func unusedModel(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the model was called: %s %s", r.Method, r.URL.Path)
		http.Error(w, `{"error": {"message": "not expected"}}`, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

// runWithStdin is runCmd for a stdin that isn't a string.
func runWithStdin(t *testing.T, ctx context.Context, stdin io.Reader, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := run(ctx, args, stdin, &stdout, &stderr)
	return stdout.String(), stderr.String(), err
}

// readFails is a stdin that fails the test if it is read.
type readFails struct{ t *testing.T }

func (r readFails) Read([]byte) (int, error) {
	r.t.Error("stdin was read in merge request mode")
	return 0, io.EOF
}

// postedNotes splits the notes on project!iid into inline comments, which
// sit on a diff line, and plain notes, such as the summary.
func postedNotes(s *gitlabtest.Server, project string, iid int) (inline, plain []gitlabtest.Note) {
	for _, d := range s.Discussions(project, iid) {
		for _, n := range d.Notes {
			if n.Position != nil {
				inline = append(inline, n)
			} else {
				plain = append(plain, n)
			}
		}
	}
	return inline, plain
}

// writes counts the requests that could change something on the fake GitLab.
func writes(s *gitlabtest.Server) int {
	return s.Count(http.MethodPost, "") + s.Count(http.MethodPut, "") +
		s.Count(http.MethodPatch, "") + s.Count(http.MethodDelete, "")
}

// finalLine returns body's last line, ignoring trailing whitespace: where the
// markers sit.
func finalLine(body string) string {
	body = strings.TrimRight(body, " \t\r\n")
	return body[strings.LastIndexByte(body, '\n')+1:]
}

// checkSummary checks that project!iid has exactly one plain note, the
// summary, and that it holds each of has. It returns the note's body.
func checkSummary(t *testing.T, s *gitlabtest.Server, project string, iid int, has ...string) string {
	t.Helper()
	_, plain := postedNotes(s, project, iid)
	if len(plain) != 1 {
		t.Fatalf("%d plain notes, want 1 summary: %+v", len(plain), plain)
	}
	body := plain[0].Body
	if got := finalLine(body); got != "<!-- police:summary -->" {
		t.Errorf("summary ends with %q, want the summary marker:\n%s", got, body)
	}
	for _, want := range append([]string{"Police review"}, has...) {
		if !strings.Contains(body, want) {
			t.Errorf("summary has no %q:\n%s", want, body)
		}
	}
	return body
}

// TestReviewMR checks the flow against a fake GitLab: one comment on the added
// line at the merge request's commits, one summary, and diff mode's stdout.
func TestReviewMR(t *testing.T) {
	tests := []struct {
		name    string
		project string
		iid     int
		ref     string
	}{
		{name: "group and project", project: "g/p", iid: 1, ref: "g/p!1"},
		// The project path is one URL segment, so its slashes must reach GitLab escaped.
		{name: "subgroup", project: "g/sub/p", iid: 7, ref: "g/sub/p!7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := fakeGitLab(t, tt.project, tt.iid, oneFile)
			gitlabEnv(t, s, fakeModel(t, finding))

			stdout, stderr, err := runCmd(t, t.Context(), "", "review", "--mr", tt.ref)
			if err != nil {
				t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
			}
			if stdout != oneFileText {
				t.Errorf("stdout:\n%s\nwant:\n%s", stdout, oneFileText)
			}

			inline, _ := postedNotes(s, tt.project, tt.iid)
			if len(inline) != 1 {
				t.Fatalf("%d inline comments, want 1: %+v", len(inline), inline)
			}
			c := inline[0]
			p := c.Position
			if p.NewPath != "a.go" || p.OldPath != "a.go" || p.NewLine == nil || *p.NewLine != 2 {
				t.Errorf("position %+v, want a.go line 2", *p)
			}
			if p.OldLine != nil {
				t.Errorf("old_line = %d, want none for an added line", *p.OldLine)
			}
			if p.BaseSHA != mrRefs.BaseSHA || p.StartSHA != mrRefs.StartSHA || p.HeadSHA != mrRefs.HeadSHA {
				t.Errorf("position SHAs %s %s %s, want the merge request's %+v", p.BaseSHA, p.StartSHA, p.HeadSHA, mrRefs)
			}
			if !strings.Contains(c.Body, "Called at package init") {
				t.Errorf("comment has no finding title:\n%s", c.Body)
			}
			if last := finalLine(c.Body); !strings.HasPrefix(last, "<!-- police:fp:") || !strings.HasSuffix(last, " -->") {
				t.Errorf("comment ends with %q, want the fingerprint marker", last)
			}

			// The summary names the model the run used.
			checkSummary(t, s, tt.project, tt.iid, "1 new comment", "`m`")
		})
	}
}

// TestReviewMRJSON checks that --format json prints the same JSON as diff mode
// does for the same diff and model reply.
func TestReviewMRJSON(t *testing.T) {
	s := fakeGitLab(t, "g/p", 1, oneFile)
	gitlabEnv(t, s, fakeModel(t, finding))

	stdout, stderr, err := runCmd(t, t.Context(), "", "review", "--mr", "g/p!1", "--format", "json")
	if err != nil {
		t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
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

	diffOut, _, err := runCmd(t, t.Context(), oneFile, "review", "--format", "json")
	if err != nil {
		t.Fatalf("diff mode: %v", err)
	}
	if stdout != diffOut {
		t.Errorf("merge request mode JSON:\n%s\ndiff mode JSON:\n%s\nwant them the same", stdout, diffOut)
	}
}

// TestReviewMRRerun checks that a second run on an unchanged merge request
// posts no new comment and updates the summary instead of adding one.
func TestReviewMRRerun(t *testing.T) {
	s := fakeGitLab(t, "g/p", 1, oneFile)
	gitlabEnv(t, s, fakeModel(t, finding))

	first, _, err := runCmd(t, t.Context(), "", "review", "--mr", "g/p!1")
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	second, stderr, err := runCmd(t, t.Context(), "", "review", "--mr", "g/p!1")
	if err != nil {
		t.Fatalf("second run: %v\nstderr:\n%s", err, stderr)
	}

	if inline, _ := postedNotes(s, "g/p", 1); len(inline) != 1 {
		t.Errorf("%d inline comments after two runs, want 1", len(inline))
	}
	checkSummary(t, s, "g/p", 1, "1 already on this merge request")
	if n := s.Count(http.MethodPost, "/discussions"); n != 1 {
		t.Errorf("%d POSTs of a discussion, want 1", n)
	}
	if n := s.Count(http.MethodPost, "/notes"); n != 1 {
		t.Errorf("%d POSTs of a note, want 1: the rerun must update the summary", n)
	}
	if n := s.Count(http.MethodPut, ""); n != 1 {
		t.Errorf("%d PUTs, want the summary updated once", n)
	}
	// The finding is still in the result, though its comment was already there.
	if second != first {
		t.Errorf("second run printed:\n%s\nfirst run printed:\n%s\nwant the same", second, first)
	}
}

// TestReviewMRGitLabURL checks where the GitLab address comes from:
// POLICE_GITLAB_URL, else the CI_SERVER_URL that GitLab CI sets.
func TestReviewMRGitLabURL(t *testing.T) {
	tests := []struct {
		name   string
		police bool   // POLICE_GITLAB_URL is the fake's address
		ci     string // CI_SERVER_URL: "fake" for the fake's address
	}{
		{name: "POLICE_GITLAB_URL", police: true},
		{name: "CI_SERVER_URL fallback", ci: "fake"},
		// Nothing listens on port 1, so using CI_SERVER_URL here would fail.
		{name: "POLICE_GITLAB_URL beats CI_SERVER_URL", police: true, ci: "http://127.0.0.1:1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := fakeGitLab(t, "g/p", 1, oneFile)
			gitlabEnv(t, s, fakeModel(t, finding))
			if !tt.police {
				t.Setenv("POLICE_GITLAB_URL", "")
			}
			ci := tt.ci
			if ci == "fake" {
				ci = s.URL()
			}
			t.Setenv("CI_SERVER_URL", ci)

			stdout, stderr, err := runCmd(t, guardCtx(t), "", "review", "--mr", "g/p!1")
			if err != nil {
				t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
			}
			if stdout != oneFileText {
				t.Errorf("stdout:\n%s\nwant:\n%s", stdout, oneFileText)
			}
			if inline, _ := postedNotes(s, "g/p", 1); len(inline) != 1 {
				t.Errorf("%d inline comments, want 1", len(inline))
			}
		})
	}
}

// TestReviewMRUsageErrors checks the mistakes that must stop a merge request
// review with exit code 2, before anything is posted.
func TestReviewMRUsageErrors(t *testing.T) {
	tests := []struct {
		name      string
		args      []string          // after "review"
		env       map[string]string // set after gitlabEnv
		errHas    []string
		stderrHas string
	}{
		// The file doesn't exist, so opening it before the check would give another error.
		{name: "with --file", args: []string{"--mr", "g/p!1", "--file", "no-such.diff"}, errHas: []string{"--mr", "--file"}},
		{name: "with --file first", args: []string{"--file", "no-such.diff", "--mr", "g/p!1"}, errHas: []string{"--mr", "--file"}},
		// An unset CI variable expands to nothing; that must not fall back to reading stdin.
		{name: "empty with =", args: []string{"--mr="}, errHas: []string{"--mr is empty"}},
		{name: "empty argument", args: []string{"--mr", ""}, errHas: []string{"--mr is empty"}},
		{name: "no merge request number", args: []string{"--mr", "g/p"}, errHas: []string{"g/p"}},
		{name: "number not a number", args: []string{"--mr", "g/p!x"}, errHas: []string{"g/p!x"}},
		{name: "no project", args: []string{"--mr", "!1"}, errHas: []string{"!1"}},
		{name: "project without group", args: []string{"--mr", "p!1"}, errHas: []string{"p!1"}},
		{name: "number zero", args: []string{"--mr", "g/p!0"}, errHas: []string{"g/p!0"}},
		{name: "no token", args: []string{"--mr", "g/p!1"}, env: map[string]string{"POLICE_GITLAB_TOKEN": ""},
			errHas: []string{"POLICE_GITLAB_TOKEN"}},
		// A CI variable left blank holds spaces or a newline rather than nothing.
		{name: "blank token", args: []string{"--mr", "g/p!1"}, env: map[string]string{"POLICE_GITLAB_TOKEN": " \n"},
			errHas: []string{"POLICE_GITLAB_TOKEN"}},
		{name: "token with a space", args: []string{"--mr", "g/p!1"},
			env: map[string]string{"POLICE_GITLAB_TOKEN": secretToken[:8] + " " + secretToken[8:]}, errHas: []string{"token"}},
		{name: "GitLab URL without a scheme", args: []string{"--mr", "g/p!1"}, env: map[string]string{"POLICE_GITLAB_URL": "gitlab.example.com"},
			errHas: []string{"gitlab.example.com"}},
		{name: "no GitLab URL", args: []string{"--mr", "g/p!1"}, env: map[string]string{"POLICE_GITLAB_URL": "", "CI_SERVER_URL": ""},
			errHas: []string{"POLICE_GITLAB_URL"}},
		{name: "no model", args: []string{"--mr", "g/p!1"}, env: map[string]string{"POLICE_MODEL_URL": "", "POLICE_MODEL": ""},
			errHas: []string{"no model"}},
		{name: "extra argument", args: []string{"--mr", "g/p!1", "extra"}, errHas: []string{"takes no arguments"}},
		// The token comes from the environment only, never from a flag.
		{name: "token flag", args: []string{"--mr", "g/p!1", "--gitlab-token", "x"}, stderrHas: "flag provided but not defined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := fakeGitLab(t, "g/p", 1, oneFile)
			gitlabEnv(t, s, unusedModel(t))
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			stdout, stderr, err := runWithStdin(t, guardCtx(t), readFails{t}, append([]string{"review"}, tt.args...)...)
			if !errors.Is(err, errUsage) {
				t.Fatalf("err = %v, want an error wrapping errUsage\nstderr:\n%s", err, stderr)
			}
			for _, want := range tt.errHas {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to name %q", err, want)
				}
			}
			if strings.Contains(err.Error(), secretToken[8:]) {
				t.Errorf("err = %v holds part of the token", err)
			}
			if !strings.Contains(stderr, tt.stderrHas) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tt.stderrHas)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing for a usage error", stdout)
			}
			if n := writes(s); n != 0 {
				t.Errorf("%d writes to GitLab, want none", n)
			}
		})
	}
}

// TestReviewMRIgnoresStdin checks that merge request mode never reads stdin,
// and doesn't refuse to run when stdin is a terminal, as in a CI job.
func TestReviewMRIgnoresStdin(t *testing.T) {
	devNull, err := os.Open(os.DevNull) // a character device, like a terminal
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()

	tests := []struct {
		name  string
		stdin io.Reader
	}{
		{name: "read fails the test", stdin: readFails{t}},
		{name: "terminal", stdin: devNull},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := fakeGitLab(t, "g/p", 1, oneFile)
			gitlabEnv(t, s, fakeModel(t, finding))

			stdout, stderr, err := runWithStdin(t, t.Context(), tt.stdin, "review", "--mr", "g/p!1")
			if err != nil {
				t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
			}
			if stdout != oneFileText {
				t.Errorf("stdout:\n%s\nwant:\n%s", stdout, oneFileText)
			}
		})
	}
}

// TestReviewMRNotReviewed checks that a repository with reviews turned off,
// or a draft, ends with exit code 0, an empty result and nothing posted.
func TestReviewMRNotReviewed(t *testing.T) {
	tests := []struct {
		name   string
		config string // .police.yml on main; "" for none
		draft  bool
		format string
		want   string
	}{
		{name: "turned off", config: "enabled: false\n", format: "text", want: "No findings.\n"},
		{name: "turned off json", config: "enabled: false\n", format: "json", want: emptyJSON},
		{name: "draft", draft: true, format: "text", want: "No findings.\n"},
		{name: "draft json", draft: true, format: "json", want: emptyJSON},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := fakeGitLab(t, "g/p", 1, oneFile)
			if tt.draft {
				s.AddMR("g/p", 1, gitlabtest.MR{
					Title: "Draft: add x", TargetBranch: "main", Draft: true,
					Refs: mrRefs, Files: gitlabtest.FilesFromGitDiff(oneFile),
				})
			}
			if tt.config != "" {
				s.AddFile("g/p", "main", ".police.yml", []byte(tt.config))
			}
			gitlabEnv(t, s, unusedModel(t))

			stdout, stderr, err := runCmd(t, t.Context(), "", "review", "--mr", "g/p!1", "--format", tt.format)
			if err != nil {
				t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
			}
			if stdout != tt.want {
				t.Errorf("stdout = %q, want %q", stdout, tt.want)
			}
			if n := writes(s); n != 0 {
				t.Errorf("%d writes to GitLab, want none", n)
			}
		})
	}
}

// TestReviewMRBadConfig checks that a .police.yml that doesn't parse is exit code
// 1, not 2, with nothing posted: it is the repository's mistake, not the command's.
func TestReviewMRBadConfig(t *testing.T) {
	s := fakeGitLab(t, "g/p", 1, oneFile)
	s.AddFile("g/p", "main", ".police.yml", []byte("enabled: maybe\n"))
	gitlabEnv(t, s, unusedModel(t))

	_, stderr, err := runCmd(t, t.Context(), "", "review", "--mr", "g/p!1")
	if err == nil {
		t.Fatalf("no error\nstderr:\n%s", stderr)
	}
	if errors.Is(err, errUsage) {
		t.Errorf("err = %v wraps errUsage; want exit code 1, not 2", err)
	}
	if !strings.Contains(err.Error(), ".police.yml") {
		t.Errorf("err = %v, want it to name .police.yml", err)
	}
	if n := writes(s); n != 0 {
		t.Errorf("%d writes to GitLab, want none", n)
	}
}

// TestReviewMRTimeout checks that when --timeout runs out part-way, the comments
// so far and a "Stopped early" summary are still posted, and the exit code is 1.
func TestReviewMRTimeout(t *testing.T) {
	s := fakeGitLab(t, "g/p", 1, oneFile+strings.ReplaceAll(oneFile, "a.go", "b.go"))
	gitlabEnv(t, s, slowModel(t, finding)) // answers for a.go, then hangs on b.go

	start := time.Now()
	stdout, stderr, err := runCmd(t, guardCtx(t), "", "review", "--mr", "g/p!1", "--timeout", "1s")
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("run took %v; the limit should have stopped it after about 1s", took)
	}
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errUsage) {
		t.Fatalf("err = %v, want context.DeadlineExceeded and not a usage error\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(err.Error(), "timeout") || !strings.Contains(err.Error(), "ran out") {
		t.Errorf("err = %v, want it to say the --timeout ran out", err)
	}
	if want := "a.go:2: high: Called at package init"; !strings.HasPrefix(stdout, want) {
		t.Errorf("stdout = %q, want it to start with the finding on a.go:2", stdout)
	}

	inline, _ := postedNotes(s, "g/p", 1)
	if len(inline) != 1 || inline[0].Position.NewPath != "a.go" {
		t.Errorf("inline comments %+v, want one on a.go", inline)
	}
	checkSummary(t, s, "g/p", 1, "Stopped early", "1 new comment")
}

// TestReviewMRTimeoutFetching checks that --timeout also covers the calls to
// GitLab: a GitLab that never answers ends the run with the limit's error.
func TestReviewMRTimeoutFetching(t *testing.T) {
	s := fakeGitLab(t, "g/p", 1, oneFile)
	s.Queue(http.MethodGet, "/merge_requests/1", gitlabtest.Response{Hang: true})
	gitlabEnv(t, s, unusedModel(t))

	start := time.Now()
	_, stderr, err := runCmd(t, guardCtx(t), "", "review", "--mr", "g/p!1", "--timeout", "200ms")
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("run took %v; the limit should have stopped it after 200ms", took)
	}
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errUsage) {
		t.Fatalf("err = %v, want context.DeadlineExceeded and not a usage error\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(err.Error(), "ran out") {
		t.Errorf("err = %v, want it to say the --timeout ran out", err)
	}
	if n := writes(s); n != 0 {
		t.Errorf("%d writes to GitLab, want none", n)
	}
}

// TestReviewMRCanceled checks that Ctrl-C or SIGTERM before the review starts
// is reported as a cancel, with nothing posted.
func TestReviewMRCanceled(t *testing.T) {
	s := fakeGitLab(t, "g/p", 1, oneFile)
	gitlabEnv(t, s, unusedModel(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _, err := runCmd(t, ctx, "", "review", "--mr", "g/p!1", "--timeout", "1m")
	if !errors.Is(err, context.Canceled) || errors.Is(err, errUsage) || strings.Contains(err.Error(), "ran out") {
		t.Errorf("err = %v, want context.Canceled and nothing about the time limit", err)
	}
	if n := writes(s); n != 0 {
		t.Errorf("%d writes to GitLab, want none", n)
	}
}

// TestReviewMRTests checks that --tests reaches the merge request review: a
// test file is skipped without it and reviewed with it.
func TestReviewMRTests(t *testing.T) {
	testFile := strings.ReplaceAll(oneFile, "a.go", "a_test.go")
	tests := []struct {
		name       string
		args       []string // after the ref
		wantPrefix string
		wantInline int
	}{
		{name: "without --tests", wantPrefix: "Not reviewed:\n  a_test.go: test file\n\nNo findings. 1 skipped.\n"},
		{name: "with --tests", args: []string{"--tests"}, wantPrefix: "a_test.go:2: high: Called at package init", wantInline: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := fakeGitLab(t, "g/p", 1, testFile)
			gitlabEnv(t, s, fakeModel(t, finding))

			args := append([]string{"review", "--mr", "g/p!1"}, tt.args...)
			stdout, stderr, err := runCmd(t, t.Context(), "", args...)
			if err != nil {
				t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
			}
			if !strings.HasPrefix(stdout, tt.wantPrefix) {
				t.Errorf("stdout = %q, want it to start with %q", stdout, tt.wantPrefix)
			}
			if inline, _ := postedNotes(s, "g/p", 1); len(inline) != tt.wantInline {
				t.Errorf("%d inline comments, want %d", len(inline), tt.wantInline)
			}
			checkSummary(t, s, "g/p", 1)
		})
	}
}

// TestReviewMRTokenHygiene checks that the GitLab token is in no output or error,
// and goes only to GitLab in its PRIVATE-TOKEN header, never to the model.
func TestReviewMRTokenHygiene(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(s *gitlabtest.Server)
		wantErr bool
	}{
		{name: "accepted", setup: func(s *gitlabtest.Server) { s.SetToken(secretToken) }},
		{name: "401", setup: func(s *gitlabtest.Server) { s.SetToken("someone-elses-token") }, wantErr: true},
		{name: "401 echoing the token", wantErr: true, setup: func(s *gitlabtest.Server) {
			s.SetToken(secretToken)
			s.Queue(http.MethodGet, "/merge_requests/1", gitlabtest.Response{
				Status: http.StatusUnauthorized, Body: `{"message": "401 Unauthorized: bad token ` + secretToken + `"}`,
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := fakeGitLab(t, "g/p", 1, oneFile)
			tt.setup(s)
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), secretToken) || strings.Contains(r.URL.String(), secretToken) {
					t.Error("the GitLab token was sent to the model")
				}
				for k, vs := range r.Header {
					if strings.Contains(strings.Join(vs, " "), secretToken) {
						t.Errorf("the GitLab token was sent to the model in its %s header", k)
					}
				}
				writeReply(w, finding)
			}))
			defer model.Close()
			gitlabEnv(t, s, model.URL+"/v1")
			t.Setenv("POLICE_GITLAB_TOKEN", secretToken)

			stdout, stderr, err := runCmd(t, t.Context(), "", "review", "--mr", "g/p!1", "--verbose")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want an error: %v\nstderr:\n%s", err, tt.wantErr, stderr)
			}
			if err != nil {
				if errors.Is(err, errUsage) {
					t.Errorf("err = %v wraps errUsage; a token GitLab refuses is exit code 1, not 2", err)
				}
				if !strings.Contains(err.Error(), "401") {
					t.Errorf("err = %v, want it to give GitLab's 401", err)
				}
				if strings.Contains(err.Error(), secretToken) {
					t.Errorf("the error holds the token: %v", err)
				}
			}
			if strings.Contains(stdout, secretToken) {
				t.Errorf("stdout holds the token:\n%s", stdout)
			}
			if strings.Contains(stderr, secretToken) {
				t.Errorf("stderr holds the token:\n%s", stderr)
			}
			for _, r := range s.Requests() {
				if strings.Contains(r.RequestURI, secretToken) || bytes.Contains(r.Body, []byte(secretToken)) {
					t.Errorf("%s %s: the token is in the URL or the body", r.Method, r.Path)
				}
				for k, vs := range r.Header {
					if k != "Private-Token" && strings.Contains(strings.Join(vs, " "), secretToken) {
						t.Errorf("%s %s: the token is in the %s header", r.Method, r.Path, k)
					}
				}
			}
		})
	}
}

// TestReviewMRHelp checks that review -h explains merge request mode and its settings.
func TestReviewMRHelp(t *testing.T) {
	stdout, stderr, err := runCmd(t, t.Context(), "", "review", "-h")
	if err != nil || stdout != "" {
		t.Fatalf("err %v, stdout %q; want neither", err, stdout)
	}
	for _, want := range []string{"-mr", "POLICE_GITLAB_URL", "POLICE_GITLAB_TOKEN"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("help has no %q:\n%s", want, stderr)
		}
	}
}

// TestHelpMR checks that the top-level help says police can review a merge request.
func TestHelpMR(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		t.Run(arg, func(t *testing.T) {
			stdout, _, err := runCmd(t, t.Context(), "", arg)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if !strings.Contains(strings.ToLower(stdout), "merge request") {
				t.Errorf("help says nothing about merge requests:\n%s", stdout)
			}
		})
	}
}

// TestCITemplate checks that the CI template's police-review job runs on merge
// request pipelines, gives way to newer ones, and runs one review per MR at a time.
func TestCITemplate(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "police.gitlab-ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("the template is not YAML: %v", err)
	}
	job, ok := doc["police-review"].(map[string]any)
	if !ok {
		t.Fatal("no police-review job in the template")
	}

	// A merge train pipeline is a merge_request_event too, and GitLab acts on the
	// first rule that matches, so the train's exclusion must come first.
	train, onMR := -1, -1
	rules, _ := job["rules"].([]any)
	for i, r := range rules {
		rule, _ := r.(map[string]any)
		cond, _ := rule["if"].(string)
		switch {
		case train < 0 && strings.Contains(cond, `$CI_MERGE_REQUEST_EVENT_TYPE == "merge_train"`) && rule["when"] == "never":
			train = i
		case onMR < 0 && strings.Contains(cond, `$CI_PIPELINE_SOURCE == "merge_request_event"`) && rule["when"] != "never":
			onMR = i
		}
	}
	if onMR < 0 {
		t.Errorf(`rules %v: none runs the job when $CI_PIPELINE_SOURCE == "merge_request_event"`, job["rules"])
	}
	if train < 0 {
		t.Errorf(`rules %v: none has when: never for $CI_MERGE_REQUEST_EVENT_TYPE == "merge_train"`, job["rules"])
	} else if onMR >= 0 && train > onMR {
		t.Errorf("rules %v: the merge train rule is number %d, after the merge request rule at %d; want it first", job["rules"], train, onMR)
	}
	if job["interruptible"] != true {
		t.Errorf("interruptible = %v, want true, so a newer pipeline cancels this one", job["interruptible"])
	}
	if group, _ := job["resource_group"].(string); !strings.Contains(group, "CI_MERGE_REQUEST_IID") {
		t.Errorf("resource_group = %q, want one per merge request, using CI_MERGE_REQUEST_IID", group)
	}

	var script string
	switch v := job["script"].(type) {
	case string:
		script = v
	case []any:
		for _, line := range v {
			s, _ := line.(string)
			script += s + "\n"
		}
	}
	if !strings.Contains(script, "police review --mr") || !strings.Contains(script, "CI_MERGE_REQUEST_IID") {
		t.Errorf("script %q, want it to run police review --mr on this merge request", script)
	}

	// The secrets belong in masked CI/CD variables, never in the template.
	for _, vars := range []any{doc["variables"], job["variables"]} {
		m, _ := vars.(map[string]any)
		for _, name := range []string{"POLICE_GITLAB_TOKEN", "POLICE_MODEL_API_KEY"} {
			v := m[name]
			if full, ok := v.(map[string]any); ok {
				v = full["value"]
			}
			if s, _ := v.(string); s != "" && !strings.HasPrefix(s, "$") {
				t.Errorf("variables set %s to a value; it must come from a masked CI/CD variable", name)
			}
		}
	}
}
