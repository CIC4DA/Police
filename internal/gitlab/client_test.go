package gitlab

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CIC4DA/police/internal/gitlab/gitlabtest"
	"github.com/CIC4DA/police/internal/review"
)

const project = "group/sub/project"

var (
	ref      = review.MRRef{Project: project, IID: 42}
	testRefs = review.DiffRefs{
		BaseSHA:  strings.Repeat("b", 40),
		StartSHA: strings.Repeat("c", 40),
		HeadSHA:  "0123456789abcdef0123456789abcdef01234567",
	}
	testMR = gitlabtest.MR{
		Title: "Add things", WebURL: "https://gitlab.example/group/sub/project/-/merge_requests/42",
		TargetBranch: "main", Refs: testRefs,
	}
)

// newClient returns a Client for s over the network.
func newClient(t *testing.T, s *gitlabtest.Server) *Client {
	t.Helper()
	c, err := New(Config{BaseURL: s.URL(), Token: gitlabtest.Token})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// newFakeTimeClient returns a Client that reaches s with no network, for use
// inside a synctest bubble, where retry waits take no real time.
func newFakeTimeClient(t *testing.T, s *gitlabtest.Server) *Client {
	t.Helper()
	c, err := New(Config{BaseURL: "https://gitlab.test", Token: gitlabtest.Token, HTTPClient: s.HTTPClient()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// serveDiff returns a server holding testMR with diffText as its changes.
func serveDiff(t *testing.T, diffText string) *gitlabtest.Server {
	t.Helper()
	s := gitlabtest.New(t)
	mr := testMR
	mr.Files = gitlabtest.FilesFromGitDiff(diffText)
	s.AddMR(project, ref.IID, mr)
	return s
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../diff/testdata/diffs/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func asAPIError(t *testing.T, err error) *APIError {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v (%T), want an *APIError", err, err)
	}
	return apiErr
}

func TestNew(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"https", Config{BaseURL: "https://gitlab.example.com", Token: "t"}, false},
		{"http with port", Config{BaseURL: "http://127.0.0.1:8080", Token: "t"}, false},
		{"trailing slash", Config{BaseURL: "https://gitlab.example.com/", Token: "t"}, false},
		{"empty base URL", Config{Token: "t"}, true},
		{"relative base URL", Config{BaseURL: "gitlab.example.com", Token: "t"}, true},
		{"path only", Config{BaseURL: "/api/v4", Token: "t"}, true},
		{"not http", Config{BaseURL: "ftp://gitlab.example.com", Token: "t"}, true},
		{"no host", Config{BaseURL: "https://", Token: "t"}, true},
		{"no host with a path", Config{BaseURL: "http:///gitlab", Token: "t"}, true},
		{"empty token", Config{BaseURL: "https://gitlab.example.com"}, true},
		{"blank token", Config{BaseURL: "https://gitlab.example.com", Token: " \n"}, true},
		{"token with a space", Config{BaseURL: "https://gitlab.example.com", Token: "glpat abc"}, true},
		{"user info in URL", Config{BaseURL: "https://u:p@gitlab.example.com", Token: "t"}, true},
		{"query in URL", Config{BaseURL: "https://gitlab.example.com?x=1", Token: "t"}, true},
		{"negative timeout", Config{BaseURL: "https://gitlab.example.com", Token: "t", Timeout: -time.Second}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := New(tt.cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("New(%+v) error = %v, wantErr %v", tt.cfg, err, tt.wantErr)
			}
			if !tt.wantErr && c == nil {
				t.Error("New returned a nil Client and no error")
			}
		})
	}
}

// A base URL can hold a password or a token; New's error must not repeat it,
// since main prints errors to the CI log.
func TestNewRedactsURL(t *testing.T) {
	for _, u := range []string{
		"https://user:secret@gitlab.example/?private_token=secret#x",
		"https://user:secret@gitlab.example",
		"https://gitlab.example/?private_token=secret",
		"https://gitlab.example/#secret",
		"ftp://user:secret@gitlab.example",
		"https://user:secret@gitlab.example:port/",
		"https://user:secret@",
		"glpat-secret@gitlab.example", // no scheme, so url.Parse takes it all as a path
		"secret@gitlab.example",
	} {
		_, err := New(Config{BaseURL: u, Token: "glpat-token"})
		if err == nil {
			t.Errorf("New(%q) gave no error", u)
			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("New(%q) error %q repeats the secret", u, err)
		}
	}
}

// A token pasted into the URL setting must not reach the log, but a plain host
// name, the usual slip, is worth naming.
func TestNewSchemelessURL(t *testing.T) {
	_, err := New(Config{BaseURL: "glpat-abcdefghijklmnop", Token: "glpat-token"})
	if err == nil || strings.Contains(err.Error(), "abcdefghijklmnop") {
		t.Errorf("New with a token as the base URL: error %v, want one that doesn't repeat it", err)
	}
	_, err = New(Config{BaseURL: "gitlab.example.com", Token: "glpat-token"})
	if err == nil || !strings.Contains(err.Error(), "gitlab.example.com") {
		t.Errorf("New with a bare host: error %v, want one naming gitlab.example.com", err)
	}
}

// A token pasted after the scheme reads as a host. It is refused without
// being echoed, but a host that merely starts "gl" is an ordinary host.
func TestNewTokenShapedHost(t *testing.T) {
	_, err := New(Config{BaseURL: "https://glpat-abcdefghijklmnopqrst", Token: "glpat-token"})
	if err == nil || strings.Contains(err.Error(), "abcdefghijklmnopqrst") {
		t.Errorf("New with a token as the host: error %v, want one that doesn't repeat it", err)
	}
	for _, u := range []string{"https://glimmer-gitlab-service", "https://gl-01.corp"} {
		if _, err := New(Config{BaseURL: u, Token: "glpat-token"}); err != nil {
			t.Errorf("New(%q): %v, want it accepted", u, err)
		}
	}
}

// The Client must keep satisfying the interface the review flow uses.
var _ review.Platform = (*Client)(nil)

func TestParseRef(t *testing.T) {
	tests := []struct {
		in      string
		want    review.MRRef
		wantErr bool
	}{
		{"g/p!1", review.MRRef{Project: "g/p", IID: 1}, false},
		{"a/b/c!42", review.MRRef{Project: "a/b/c", IID: 42}, false},
		{"g/p", review.MRRef{}, true},
		{"!1", review.MRRef{}, true},
		{"p!1", review.MRRef{}, true},
		{"g/p!0", review.MRRef{}, true},
		{"g/p!x", review.MRRef{}, true},
		{"g/p!-1", review.MRRef{}, true},
		{"g/p!1!2", review.MRRef{}, true},
		{"", review.MRRef{}, true},
		{"g/p!", review.MRRef{}, true},
		{"g//p!1", review.MRRef{}, true},
		{"/g/p!1", review.MRRef{}, true},
		{"g/p/!1", review.MRRef{}, true},
		{"g/p !1", review.MRRef{}, true},
		{"g/p!+1", review.MRRef{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseRef(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseRef(%q) = %+v, %v; wantErr %v", tt.in, got, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("ParseRef(%q) = %+v, want %+v", tt.in, got, tt.want)
			}
			if !tt.wantErr && got.String() != tt.in {
				t.Errorf("ParseRef(%q).String() = %q, want it to round-trip", tt.in, got.String())
			}
		})
	}
}

// callEach makes every Platform call once, each one sending at least one request.
func callEach(ctx context.Context, c *Client) map[string]error {
	errs := map[string]error{}
	_, errs["MergeRequest"] = c.MergeRequest(ctx, ref)
	_, errs["File"] = c.File(ctx, ref, "main", ".police.yml")
	_, errs["Diff"] = c.Diff(ctx, ref)
	_, errs["PostComments"] = c.PostComments(ctx, ref, testRefs,
		[]review.Comment{{Path: "new.txt", Line: 1, Body: "b", Fingerprint: "00000000000000aa"}})
	errs["PostSummary"] = c.PostSummary(ctx, ref, "summary")
	return errs
}

func TestAuthAndEncoding(t *testing.T) {
	const token = "glpat-Zq9xDistinctiveSecret-77"
	s := serveDiff(t, readFixture(t, "new-file.diff"))
	s.SetToken(token)
	s.AddFile(project, "main", ".police.yml", []byte("enabled: true\n"))
	c, err := New(Config{BaseURL: s.URL(), Token: token})
	if err != nil {
		t.Fatal(err)
	}
	for name, err := range callEach(context.Background(), c) {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	reqs := s.Requests()
	if len(reqs) < 5 {
		t.Fatalf("got %d requests, want at least 5", len(reqs))
	}
	for _, r := range reqs {
		if got := r.Header.Get("PRIVATE-TOKEN"); got != token {
			t.Errorf("%s %s: PRIVATE-TOKEN = %q, want %q", r.Method, r.RequestURI, got, token)
		}
		if strings.Contains(r.RequestURI, token) {
			t.Errorf("%s %s: the token is in the URL", r.Method, r.RequestURI)
		}
		if r.Path != "/api/v4/user" && !strings.HasPrefix(r.RequestURI, "/api/v4/projects/group%2Fsub%2Fproject/") {
			t.Errorf("%s %s: want the project encoded as one segment, group%%2Fsub%%2Fproject", r.Method, r.RequestURI)
		}
	}
}

func TestTrailingSlashBaseURL(t *testing.T) {
	s := serveDiff(t, readFixture(t, "new-file.diff"))
	c, err := New(Config{BaseURL: s.URL() + "/", Token: gitlabtest.Token})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.MergeRequest(context.Background(), ref); err != nil {
		t.Fatalf("MergeRequest: %v", err)
	}
	if got := s.Requests()[0].RequestURI; !strings.HasPrefix(got, "/api/v4/projects/") {
		t.Errorf("RequestURI = %q, want it to start /api/v4/projects/", got)
	}
}

func TestUnauthorized(t *testing.T) {
	const token = "glpat-Zq9xDistinctiveSecret-77" // the server accepts gitlabtest.Token, not this
	s := serveDiff(t, readFixture(t, "new-file.diff"))
	c, err := New(Config{BaseURL: s.URL(), Token: token})
	if err != nil {
		t.Fatal(err)
	}
	for name, err := range callEach(context.Background(), c) {
		t.Run(name, func(t *testing.T) {
			apiErr := asAPIError(t, err)
			if apiErr.StatusCode != http.StatusUnauthorized {
				t.Errorf("StatusCode = %d, want 401", apiErr.StatusCode)
			}
			if !strings.Contains(err.Error(), "POLICE_GITLAB_TOKEN") {
				t.Errorf("error %q should say to check POLICE_GITLAB_TOKEN", err)
			}
			if strings.Contains(err.Error(), token) || strings.Contains(apiErr.Path, token) || strings.Contains(apiErr.Message, token) {
				t.Errorf("error %q holds the token", err)
			}
		})
	}
	// A 401 is final: one request per call, never a retry.
	if n := len(s.Requests()); n != 5 {
		t.Errorf("sent %d requests for 5 calls, want 5 (no retries on 401)", n)
	}
}

func TestAPIErrorFields(t *testing.T) {
	s := serveDiff(t, readFixture(t, "new-file.diff"))
	s.Queue("GET", "/merge_requests/42", gitlabtest.Response{Status: http.StatusForbidden, Body: `{"message":"403 Forbidden"}`})
	_, err := newClient(t, s).MergeRequest(context.Background(), ref)
	apiErr := asAPIError(t, err)
	if apiErr.StatusCode != 403 || apiErr.Method != "GET" || !strings.Contains(apiErr.Path, "merge_requests/42") ||
		!strings.Contains(apiErr.Message, "403 Forbidden") {
		t.Errorf("APIError = %+v, want 403 GET .../merge_requests/42 with GitLab's message", *apiErr)
	}
	if n := s.Count("GET", "/merge_requests/42"); n != 1 {
		t.Errorf("sent %d GETs, want 1: a 403 isn't retried", n)
	}
}

func TestMergeRequest(t *testing.T) {
	tests := []struct {
		name string
		mr   gitlabtest.MR
		want review.MergeRequest
	}{
		{"ready", testMR, review.MergeRequest{Title: testMR.Title, WebURL: testMR.WebURL, TargetBranch: "main"}},
		{"draft", gitlabtest.MR{Title: "Draft: WIP", WebURL: "https://g/x", TargetBranch: "release/1.2", Draft: true, Refs: testRefs},
			review.MergeRequest{Title: "Draft: WIP", WebURL: "https://g/x", TargetBranch: "release/1.2", Draft: true}},
		{"no diff refs yet", gitlabtest.MR{Title: "T", TargetBranch: "dev", Refs: testRefs, EmptyRefs: -1},
			review.MergeRequest{Title: "T", TargetBranch: "dev"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := gitlabtest.New(t)
			s.AddMR(project, ref.IID, tt.mr)
			got, err := newClient(t, s).MergeRequest(context.Background(), ref)
			if err != nil {
				t.Fatalf("MergeRequest: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestMergeRequestMissing(t *testing.T) {
	s := gitlabtest.New(t)
	s.AddMR(project, 7, testMR)
	_, err := newClient(t, s).MergeRequest(context.Background(), ref)
	if apiErr := asAPIError(t, err); apiErr.StatusCode != http.StatusNotFound {
		t.Errorf("StatusCode = %d, want 404", apiErr.StatusCode)
	}
}

// Replies only older GitLab versions or odd instances send.
func TestMergeRequestReplies(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    review.MergeRequest
		wantErr bool
	}{
		{"work_in_progress is a draft", `{"title":"T","target_branch":"main","work_in_progress":true}`,
			review.MergeRequest{Title: "T", TargetBranch: "main", Draft: true}, false},
		{"no target branch", `{"title":"T"}`, review.MergeRequest{}, true},
		{"not JSON", `<html>maintenance</html>`, review.MergeRequest{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := serveDiff(t, readFixture(t, "new-file.diff"))
			s.Queue("GET", "/merge_requests/42", gitlabtest.Response{Status: 200, Body: tt.body})
			got, err := newClient(t, s).MergeRequest(context.Background(), ref)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("got %+v, %v; want %+v, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

// The instance root may carry a path, and the API's own URL is accepted too.
func TestBaseURLPath(t *testing.T) {
	tests := []struct{ suffix, wantPrefix string }{
		{"/api/v4", "/api/v4/projects/"},
		{"/api/v4/", "/api/v4/projects/"},
		{"/gitlab", "/gitlab/api/v4/projects/"},
	}
	for _, tt := range tests {
		t.Run(tt.suffix, func(t *testing.T) {
			s := serveDiff(t, readFixture(t, "new-file.diff"))
			c, err := New(Config{BaseURL: s.URL() + tt.suffix, Token: gitlabtest.Token})
			if err != nil {
				t.Fatal(err)
			}
			c.MergeRequest(context.Background(), ref) // the fake serves only /api/v4, so /gitlab gets a 404
			if got := s.Requests()[0].RequestURI; !strings.HasPrefix(got, tt.wantPrefix) {
				t.Errorf("RequestURI = %q, want it to start %q", got, tt.wantPrefix)
			}
		})
	}
}

func TestBadRef(t *testing.T) {
	s := serveDiff(t, readFixture(t, "new-file.diff"))
	c := newClient(t, s)
	for _, r := range []review.MRRef{{}, {Project: project}, {Project: project, IID: -1}, {IID: 42}} {
		if _, err := c.MergeRequest(context.Background(), r); err == nil {
			t.Errorf("MergeRequest(%+v) gave no error", r)
		}
		if _, err := c.File(context.Background(), r, "main", ".police.yml"); err == nil {
			t.Errorf("File(%+v) gave no error", r)
		}
	}
	if _, err := c.File(context.Background(), ref, "", ".police.yml"); err == nil {
		t.Error("File with no branch gave no error")
	}
	if n := len(s.Requests()); n != 0 {
		t.Errorf("sent %d requests for bad arguments, want 0", n)
	}
}

// A redirect could carry the token to another host, so it is never followed.
func TestRedirectNotFollowed(t *testing.T) {
	other := gitlabtest.New(t)
	s := serveDiff(t, readFixture(t, "new-file.diff"))
	s.Queue("GET", "/merge_requests/42", gitlabtest.Response{Status: http.StatusFound,
		Header: http.Header{"Location": {other.URL() + "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/42"}}})
	_, err := newClient(t, s).MergeRequest(context.Background(), ref)
	if apiErr := asAPIError(t, err); apiErr.StatusCode != http.StatusFound {
		t.Errorf("StatusCode = %d, want 302", apiErr.StatusCode)
	}
	if n := len(other.Requests()); n != 0 {
		t.Errorf("the redirect target got %d requests, want 0", n)
	}
}

func TestAPIErrorMessage(t *testing.T) {
	const token = "glpat-Zq9xDistinctiveSecret-77"
	tests := []struct {
		name, body string
		want       []string // parts of Message
		notWant    []string
	}{
		{"message string", `{"message":"404 Project Not Found"}`, []string{"404 Project Not Found"}, nil},
		{"field errors", `{"message":{"note":["can't be blank"]}}`, []string{"note", "can't be blank"}, nil},
		{"OAuth error", `{"error":"invalid_token","error_description":"Token was revoked"}`, []string{"invalid_token", "Token was revoked"}, nil},
		{"HTML page", "<html>" + strings.Repeat("Bad gateway. ", 100) + "</html>", []string{"<html>Bad gateway."}, nil},
		{"echoed token", `{"message":"bad header PRIVATE-TOKEN: ` + token + `"}`, []string{"bad header"}, []string{token}},
		{"control characters", "{\"message\":\"line1\\nline2\\u001b[31m\"}", []string{"line1"}, []string{"\n", "\x1b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := serveDiff(t, readFixture(t, "new-file.diff"))
			s.SetToken(token)
			s.Queue("GET", "/merge_requests/42", gitlabtest.Response{Status: http.StatusUnprocessableEntity, Body: tt.body})
			c, err := New(Config{BaseURL: s.URL(), Token: token})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.MergeRequest(context.Background(), ref)
			apiErr := asAPIError(t, err)
			for _, w := range tt.want {
				if !strings.Contains(apiErr.Message, w) {
					t.Errorf("Message %q should hold %q", apiErr.Message, w)
				}
			}
			for _, w := range tt.notWant {
				if strings.Contains(err.Error(), w) {
					t.Errorf("error %q should not hold %q", err, w)
				}
			}
			if len(apiErr.Message) > 300 {
				t.Errorf("Message is %d bytes; a long body should be cut", len(apiErr.Message))
			}
		})
	}
}

func TestRetryAfterForms(t *testing.T) {
	tests := []struct {
		name     string
		value    func() string
		min, max time.Duration
	}{
		{"HTTP date", func() string { return time.Now().Add(5 * time.Second).UTC().Format(http.TimeFormat) }, 4 * time.Second, 6 * time.Second},
		{"past date", func() string { return time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat) }, 0, 2 * time.Second},
		{"huge", func() string { return "999999999999" }, time.Second, 2 * time.Minute},
		{"zero", func() string { return "0" }, 0, 2 * time.Second},
		{"junk", func() string { return "soon" }, 0, 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := serveDiff(t, readFixture(t, "new-file.diff"))
				s.Queue("GET", "/merge_requests/42", gitlabtest.Response{Status: 429, Header: http.Header{"Retry-After": {tt.value()}}})
				start := time.Now()
				if _, err := newFakeTimeClient(t, s).MergeRequest(context.Background(), ref); err != nil {
					t.Fatalf("MergeRequest: %v", err)
				}
				if took := time.Since(start); took < tt.min || took > tt.max {
					t.Errorf("waited %v, want %v to %v", took, tt.min, tt.max)
				}
			})
		})
	}
}

func TestFile(t *testing.T) {
	s := serveDiff(t, readFixture(t, "new-file.diff"))
	s.AddFile(project, "main", ".police.yml", []byte("enabled: true\n"))
	s.AddFile(project, "main", "a/b.yml", []byte("nested: 1\n"))
	s.AddFile(project, "release/1.2", "dir with space/x.yml", []byte("branch: release\n"))
	tests := []struct {
		branch, path string
		want         string
		wantURI      string // a part of the RequestURI
	}{
		{"main", ".police.yml", "enabled: true\n", "/repository/files/.police.yml/raw?"},
		{"main", "a/b.yml", "nested: 1\n", "/repository/files/a%2Fb.yml/raw?"},
		{"release/1.2", "dir with space/x.yml", "branch: release\n", "/repository/files/dir%20with%20space%2Fx.yml/raw?"},
	}
	c := newClient(t, s)
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			before := len(s.Requests())
			got, err := c.File(context.Background(), ref, tt.branch, tt.path)
			if err != nil {
				t.Fatalf("File: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
			if uri := s.Requests()[before].RequestURI; !strings.Contains(uri, tt.wantURI) {
				t.Errorf("RequestURI = %q, want it to contain %q", uri, tt.wantURI)
			}
		})
	}
}

func TestFileNotFound(t *testing.T) {
	s := serveDiff(t, readFixture(t, "new-file.diff"))
	s.AddFile(project, "dev", ".police.yml", []byte("x"))
	_, err := newClient(t, s).File(context.Background(), ref, "main", ".police.yml")
	if !errors.Is(err, review.ErrNotFound) {
		t.Fatalf("err = %v, want one wrapping review.ErrNotFound", err)
	}
	if n := s.Count("GET", "/raw"); n != 1 {
		t.Errorf("sent %d GETs, want 1: a 404 isn't retried", n)
	}
}

func TestFileSizeCap(t *testing.T) {
	tests := []struct {
		name    string
		size    int
		wantErr bool
	}{
		{"exactly 1 MiB", 1 << 20, false},
		{"1 MiB and a byte", 1<<20 + 1, true},
		{"5 MiB", 5 << 20, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := serveDiff(t, readFixture(t, "new-file.diff"))
			s.AddFile(project, "main", "big.yml", bytes.Repeat([]byte("x"), tt.size))
			got, err := newClient(t, s).File(context.Background(), ref, "main", "big.yml")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("got %d bytes and no error, want an error, not a truncation", len(got))
				}
				if errors.Is(err, review.ErrNotFound) {
					t.Errorf("err = %v; an oversized file isn't a missing one", err)
				}
				return
			}
			if err != nil || len(got) != tt.size {
				t.Errorf("got %d bytes, %v; want %d bytes", len(got), err, tt.size)
			}
		})
	}
}

func TestRetries(t *testing.T) {
	r502 := gitlabtest.Response{Status: http.StatusBadGateway, Body: `{"message":"502 Bad Gateway"}`}
	r429 := gitlabtest.Response{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"1"}}, Body: `{"message":"429 Too Many Requests"}`}
	r500 := gitlabtest.Response{Status: http.StatusInternalServerError, Body: `{"message":"500 Internal Server Error"}`}

	comment := []review.Comment{{Path: "new.txt", Line: 1, Body: "b", Fingerprint: "00000000000000aa"}}
	getMR := func(ctx context.Context, c *Client) error { _, err := c.MergeRequest(ctx, ref); return err }
	getFile := func(ctx context.Context, c *Client) error {
		_, err := c.File(ctx, ref, "main", ".police.yml")
		return err
	}
	post := func(ctx context.Context, c *Client) error {
		_, err := c.PostComments(ctx, ref, testRefs, comment)
		return err
	}
	summary := func(ctx context.Context, c *Client) error { return c.PostSummary(ctx, ref, "s") }

	tests := []struct {
		name     string
		method   string
		suffix   string
		queue    []gitlabtest.Response
		call     func(context.Context, *Client) error
		wantErr  int // the APIError status wanted; 0 for success
		want     int // requests to suffix
		minDelay time.Duration
	}{
		{"GET 429 waits Retry-After", "GET", "/merge_requests/42", []gitlabtest.Response{r429}, getMR, 0, 2, time.Second},
		{"GET 502 502 then 200", "GET", "/merge_requests/42", []gitlabtest.Response{r502, r502}, getMR, 0, 3, 0},
		{"GET 500 three times", "GET", "/raw", []gitlabtest.Response{r500, r500, r500}, getFile, 500, 3, 0},
		{"GET file 500 then 200", "GET", "/raw", []gitlabtest.Response{r500}, getFile, 0, 2, 0},
		{"POST 502 is not retried", "POST", "/discussions", []gitlabtest.Response{r502}, post, 502, 1, 0},
		{"POST 429 then 201", "POST", "/discussions", []gitlabtest.Response{r429}, post, 0, 2, time.Second},
		{"note POST 500 is not retried", "POST", "/notes", []gitlabtest.Response{r500}, summary, 500, 1, 0},
		{"note POST 429 then 201", "POST", "/notes", []gitlabtest.Response{r429}, summary, 0, 2, time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := serveDiff(t, readFixture(t, "new-file.diff"))
				s.AddFile(project, "main", ".police.yml", []byte("x"))
				s.Queue(tt.method, tt.suffix, tt.queue...)
				c := newFakeTimeClient(t, s)
				start := time.Now()
				err := tt.call(context.Background(), c)
				took := time.Since(start) // fake time inside the bubble
				switch {
				case tt.wantErr == 0 && err != nil:
					t.Fatalf("err = %v, want success", err)
				case tt.wantErr != 0:
					if apiErr := asAPIError(t, err); apiErr.StatusCode != tt.wantErr {
						t.Errorf("StatusCode = %d, want %d", apiErr.StatusCode, tt.wantErr)
					}
				}
				if n := s.Count(tt.method, tt.suffix); n != tt.want {
					t.Errorf("sent %d %s requests to %s, want %d", n, tt.method, tt.suffix, tt.want)
				}
				if took < tt.minDelay {
					t.Errorf("took %v, want at least %v (Retry-After)", took, tt.minDelay)
				}
			})
		})
	}
}

func TestPutRetries(t *testing.T) {
	tests := []struct {
		name    string
		resp    gitlabtest.Response
		wantErr bool
		puts    int
	}{
		{"429 then 200", gitlabtest.Response{Status: 429, Header: http.Header{"Retry-After": {"1"}}}, false, 2},
		{"500 is not retried", gitlabtest.Response{Status: 500, Body: `{"message":"500 Internal Server Error"}`}, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := serveDiff(t, readFixture(t, "new-file.diff"))
				c := newFakeTimeClient(t, s)
				if err := c.PostSummary(context.Background(), ref, "first"); err != nil {
					t.Fatal(err)
				}
				s.Queue("PUT", "", tt.resp)
				err := c.PostSummary(context.Background(), ref, "second")
				if (err != nil) != tt.wantErr {
					t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
				}
				if n := s.Count("PUT", ""); n != tt.puts {
					t.Errorf("sent %d PUTs, want %d", n, tt.puts)
				}
			})
		})
	}
}

func TestRetryWaitStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := serveDiff(t, readFixture(t, "new-file.diff"))
		s.Queue("GET", "/merge_requests/42", gitlabtest.Response{Status: 429, Header: http.Header{"Retry-After": {"3600"}}})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		_, err := newFakeTimeClient(t, s).MergeRequest(ctx, ref)
		if err == nil {
			t.Fatal("got no error, want the ctx's")
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("took %v: the wait for Retry-After ignored the ctx", took)
		}
	})
}

func TestHangingRequest(t *testing.T) {
	tests := []struct {
		name string
		call func(context.Context, *Client) error
		path string
	}{
		{"GET", func(ctx context.Context, c *Client) error { _, err := c.MergeRequest(ctx, ref); return err }, "/merge_requests/42"},
		{"POST", func(ctx context.Context, c *Client) error { return c.PostSummary(ctx, ref, "s") }, "/notes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := serveDiff(t, readFixture(t, "new-file.diff"))
			for range 5 {
				s.Queue(tt.name, tt.path, gitlabtest.Response{Hang: true})
			}
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)
			start := time.Now()
			err := tt.call(ctx, newClient(t, s))
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want one wrapping context.Canceled", err)
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("took %v after the ctx was cancelled at 100ms", took)
			}
		})
	}
}

// Each attempt gets Config.Timeout. Fake time, so the retry backoff costs nothing.
func TestTimeout(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		call     func(context.Context, *Client) error
		path     string
		attempts int
	}{
		{"GET is retried", "GET", func(ctx context.Context, c *Client) error { _, err := c.MergeRequest(ctx, ref); return err },
			"/merge_requests/42", 3},
		{"POST is not", "POST", func(ctx context.Context, c *Client) error { return c.PostSummary(ctx, ref, "s") },
			"/notes", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := serveDiff(t, readFixture(t, "new-file.diff"))
				for range 5 {
					s.Queue(tt.method, tt.path, gitlabtest.Response{Hang: true})
				}
				c, err := New(Config{BaseURL: "https://gitlab.test", Token: gitlabtest.Token,
					HTTPClient: s.HTTPClient(), Timeout: 100 * time.Millisecond})
				if err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				if err := tt.call(context.Background(), c); err == nil {
					t.Fatal("got no error from a request that never answers")
				}
				// Retries add their backoff; the bound only has to be far below the 30s default.
				if took := time.Since(start); took > 10*time.Second {
					t.Errorf("took %v of fake time with a 100ms Timeout", took)
				}
				if n := s.Count(tt.method, tt.path); n != tt.attempts {
					t.Errorf("made %d attempts, want %d", n, tt.attempts)
				}
			})
		})
	}
}
