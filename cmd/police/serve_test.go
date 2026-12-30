package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CIC4DA/police/internal/gitlab/gitlabtest"
	"github.com/CIC4DA/police/internal/queue"
	"github.com/CIC4DA/police/internal/review"
)

// hookSecret is the webhook's secret token in these tests. Like secretToken,
// it is distinctive enough that finding it in any output is a leak.
const hookSecret = "whsec-M4tN8qL2xV6pR9kD"

// shop is the project of every merge request served in these tests.
const shop = "group/shop"

// loopback makes serve listen on a free port that only this machine can reach.
const loopback = "127.0.0.1:0"

// The X-Gitlab-Event values that can ask for a review.
const (
	mrHook   = "Merge Request Hook"
	noteHook = "Note Hook"
)

// waitLimit bounds every wait on the server, so a broken server fails a test
// in seconds instead of hanging it.
const waitLimit = 5 * time.Second

// syncBuffer collects serve's log, which its goroutines write while the test
// reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// served is police serve running in the background.
type served struct {
	addr     string // where it listens, read from its log
	log      *syncBuffer
	stop     context.CancelFunc // cancels its ctx, as SIGTERM does
	finished chan struct{}      // closed when it returns
	err      error              // what it returned; set before finished is closed
	checked  bool               // the test took err through wait, so the cleanup leaves it alone
}

// stopLimit is how soon serve must stop when nothing is in flight; a stop that
// waits out a grace instead shows a connection holding it up.
const stopLimit = 2 * time.Second

// listeningLine is the line serve logs once it listens. The time on it, like
// on every serve line, says when an event was handled.
var listeningLine = regexp.MustCompile(`(?m)^time=(\S+) level=INFO msg=listening addr=(\S+)$`)

// startServe runs police serve with args until the test ends, and returns
// once it listens.
func startServe(t *testing.T, args ...string) *served {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	sv := &served{log: &syncBuffer{}, stop: stop, finished: make(chan struct{})}
	go func() {
		sv.err = run(ctx, append([]string{"serve"}, args...), strings.NewReader(""), io.Discard, sv.log)
		close(sv.finished)
	}()
	t.Cleanup(func() {
		start := time.Now()
		stop()
		select {
		case <-sv.finished:
			// Every stop the test didn't check itself must be clean and quick, so main exits 0 at once.
			if took := time.Since(start); !sv.checked && (sv.err != nil || took > stopLimit) {
				t.Errorf("serve returned %v %v after its ctx was cancelled, want nil within %v", sv.err, took, stopLimit)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("serve still running 10s after its ctx was cancelled")
		}
		if t.Failed() {
			t.Logf("serve's log:\n%s", sv.log)
		}
	})

	deadline := time.Now().Add(waitLimit)
	for {
		if m := listeningLine.FindStringSubmatch(sv.log.String()); m != nil {
			if _, err := time.Parse(time.RFC3339, m[1]); err != nil {
				t.Errorf("the listening line's time %q: %v", m[1], err)
			}
			sv.addr = m[2]
			return sv
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve logged no listening line within %v:\n%s", waitLimit, sv.log)
		}
		select {
		case <-sv.finished:
			t.Fatalf("serve returned before listening: %v\nlog:\n%s", sv.err, sv.log)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// wait returns serve's error once it returns, failing the test if that takes
// longer than d.
func (sv *served) wait(t *testing.T, d time.Duration) error {
	t.Helper()
	select {
	case <-sv.finished:
		sv.checked = true
		return sv.err
	case <-time.After(d):
		t.Fatalf("serve still running %v after it was stopped", d)
		return nil
	}
}

// waitFor polls cond until it holds, failing the test if it doesn't within waitLimit.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("waited %v for %s", waitLimit, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// refused reports whether a new connection to addr fails, as it does once the
// server stops listening.
func refused(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return true
	}
	c.Close()
	return false
}

// checkTimestamps checks that every line of serve's log starts with its time.
func checkTimestamps(t *testing.T, log string) {
	t.Helper()
	for line := range strings.Lines(log) {
		ts, _, _ := strings.Cut(strings.TrimPrefix(line, "time="), " ")
		if _, err := time.Parse(time.RFC3339, ts); !strings.HasPrefix(line, "time=") || err != nil {
			t.Errorf("log line has no time= first: %q", line)
		}
	}
}

// holdFunc returns when the model may answer its nth request (counting from
// 1), whose body is prompt.
type holdFunc func(m *heldModel, r *http.Request, n int, prompt string)

// heldModel is an OpenAI-compatible model that answers with finding once a
// request's hold returns, counting the requests it holds at once.
type heldModel struct {
	url    string
	hold   holdFunc      // nil answers at once
	closed chan struct{} // closed at cleanup, to free held requests

	mu       sync.Mutex
	inFlight int
	peak     int
	total    int
}

func newHeldModel(t *testing.T, hold holdFunc) *heldModel {
	t.Helper()
	m := &heldModel{hold: hold, closed: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(m.closed) }) // cleanups run last first, so before Close
	m.url = srv.URL + "/v1"
	return m
}

func (m *heldModel) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// The server notices a client hanging up only once the body is read.
	body, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	m.inFlight++
	m.total++
	m.peak = max(m.peak, m.inFlight)
	n := m.total
	m.mu.Unlock()
	if m.hold != nil {
		m.hold(m, r, n, string(body))
	}
	// Counted out before the reply goes, so the count never runs ahead of the client's.
	m.mu.Lock()
	m.inFlight--
	m.mu.Unlock()
	if r.Context().Err() == nil {
		writeReply(w, finding)
	}
}

// counts returns the requests held now, the most held at once, and how many came.
func (m *heldModel) counts() (inFlight, peak, total int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inFlight, m.peak, m.total
}

// untilHangUp holds a request until the client hangs up.
func untilHangUp(m *heldModel, r *http.Request, _ int, _ string) {
	select {
	case <-r.Context().Done():
	case <-m.closed:
	}
}

// untilPeak holds each request at least minHold and until n are held at once, so
// the peak shows the concurrency; it gives up after a second if n never come.
func untilPeak(n int, minHold time.Duration) holdFunc {
	return func(m *heldModel, r *http.Request, _ int, _ string) {
		start := time.Now()
		for {
			_, peak, _ := m.counts()
			held := time.Since(start)
			if peak >= n && held >= minHold || held >= time.Second {
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-m.closed:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}
}

// shopHead is the head commit of shop!iid. Its first 8 digits, which a summary
// shows, differ from every other merge request's and from gitlabtest's.
func shopHead(iid int) string {
	return fmt.Sprintf("%08x", 0xfeed0000+iid) + strings.Repeat("e", 32)
}

// cartDiff is oneFile with the file named after iid, so the model can tell the
// merge requests apart.
func cartDiff(iid int) string {
	return strings.ReplaceAll(oneFile, "a.go", fmt.Sprintf("cart%d.go", iid))
}

// addShopMR adds shop!iid to s at shopHead(iid), with cartDiff(iid) and then
// extra as its diff.
func addShopMR(s *gitlabtest.Server, iid int, draft bool, extra string) {
	s.AddMR(shop, iid, gitlabtest.MR{
		Title:        "Add a cart",
		WebURL:       fmt.Sprintf("https://gitlab.example/%s/-/merge_requests/%d", shop, iid),
		TargetBranch: "main",
		Draft:        draft,
		Refs:         review.DiffRefs{BaseSHA: mrRefs.BaseSHA, StartSHA: mrRefs.StartSHA, HeadSHA: shopHead(iid)},
		Files:        gitlabtest.FilesFromGitDiff(cartDiff(iid) + extra),
	})
}

// shopProject is the project object of every event, as GitLab sends it.
var shopProject = map[string]any{
	"id": 12, "name": "Shop", "web_url": "https://gitlab.example/group/shop",
	"namespace": "group", "path_with_namespace": shop, "default_branch": "main",
}

// mrEvent returns a Merge Request Hook body for shop!iid, modelled on
// internal/webhook/testdata/mr-open.json. oldrev is set only for a push.
func mrEvent(iid int, action, head, oldrev string) []byte {
	attrs := map[string]any{
		"id": 500 + iid, "iid": iid, "title": "Add a cart", "source_branch": "add-cart", "target_branch": "main",
		"state": "opened", "draft": false, "work_in_progress": false, "action": action,
		"url":         fmt.Sprintf("https://gitlab.example/%s/-/merge_requests/%d", shop, iid),
		"last_commit": map[string]any{"id": head, "message": "Add a cart\n", "title": "Add a cart"},
	}
	if oldrev != "" {
		attrs["oldrev"] = oldrev
	}
	return eventJSON(map[string]any{
		"object_kind": "merge_request", "event_type": "merge_request",
		"user":    map[string]any{"id": 31, "name": "Jane Example", "username": "jane"},
		"project": shopProject, "object_attributes": attrs, "labels": []any{}, "changes": map[string]any{},
	})
}

// noteEvent returns a Note Hook body for a new comment saying note on the
// draft shop!iid, modelled on internal/webhook/testdata/note-command.json.
func noteEvent(iid int, head, note string) []byte {
	return eventJSON(map[string]any{
		"object_kind": "note", "event_type": "note",
		"user":    map[string]any{"id": 44, "name": "Sam Sample", "username": "sam"},
		"project": shopProject,
		"object_attributes": map[string]any{
			"id": 9300 + iid, "note": note, "noteable_type": "MergeRequest", "system": false, "action": "create",
			"url": fmt.Sprintf("https://gitlab.example/%s/-/merge_requests/%d#note_%d", shop, iid, 9300+iid),
		},
		"merge_request": map[string]any{
			"id": 500 + iid, "iid": iid, "title": "Draft: add a cart", "state": "opened", "draft": true,
			"last_commit": map[string]any{"id": head},
		},
	})
}

func eventJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// hookClient sends the tests' requests to serve; its timeout keeps a stuck
// server from hanging a test.
var hookClient = &http.Client{Timeout: waitLimit}

// postHook delivers a webhook event to the server at addr and returns the
// status, or 0 after reporting an error. It is safe to call from goroutines.
func postHook(t *testing.T, addr, event, token string, body []byte) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/webhooks/gitlab", bytes.NewReader(body))
	if err != nil {
		t.Error(err)
		return 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gitlab-Event", event)
	if token != "" {
		req.Header.Set("X-Gitlab-Token", token)
	}
	res, err := hookClient.Do(req)
	if err != nil {
		t.Errorf("POST /webhooks/gitlab: %v", err)
		return 0
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode
}

// serveEnv sets everything serve needs, pointing it at the GitLab at gitlabURL
// and the model at modelURL, and clears what a shell or CI job may have set.
func serveEnv(t *testing.T, gitlabURL, modelURL string) {
	noModelEnv(t)
	t.Setenv("POLICE_GITLAB_URL", gitlabURL)
	t.Setenv("POLICE_GITLAB_TOKEN", gitlabtest.Token)
	t.Setenv("POLICE_MODEL_URL", modelURL)
	t.Setenv("POLICE_MODEL", "m")
	t.Setenv("POLICE_WEBHOOK_SECRET", hookSecret)
	t.Setenv("POLICE_LISTEN", "")
	t.Setenv("POLICE_MODEL_CONCURRENCY", "")
}

// summaryOf returns the body of shop!iid's latest plain note, or "" while
// there is none.
func summaryOf(s *gitlabtest.Server, iid int) string {
	_, plain := postedNotes(s, shop, iid)
	if len(plain) == 0 {
		return ""
	}
	return plain[len(plain)-1].Body
}

// TestServeUsageErrors checks that a bad setting stops serve with exit code 2 and
// a message naming the setting, never its value, the secret or the token.
func TestServeUsageErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such.pem")
	lo := func(extra ...string) []string { return append([]string{"--listen", loopback}, extra...) }
	tests := []struct {
		name      string
		args      []string          // after "serve"
		env       map[string]string // set after serveEnv
		errHas    []string
		notHas    []string // besides the secret and the token, which no error may hold
		stderrHas string
	}{
		{name: "no webhook secret", args: lo(), env: map[string]string{"POLICE_WEBHOOK_SECRET": ""},
			errHas: []string{"POLICE_WEBHOOK_SECRET"}},
		{name: "blank webhook secret", args: lo(), env: map[string]string{"POLICE_WEBHOOK_SECRET": " \n"},
			errHas: []string{"POLICE_WEBHOOK_SECRET"}},
		// Header values arrive trimmed, so such a secret could never match.
		{name: "webhook secret ending in a space", args: lo(), env: map[string]string{"POLICE_WEBHOOK_SECRET": hookSecret + " "},
			errHas: []string{"POLICE_WEBHOOK_SECRET"}},
		{name: "webhook secret starting with a line break", args: lo(), env: map[string]string{"POLICE_WEBHOOK_SECRET": "\n" + hookSecret},
			errHas: []string{"POLICE_WEBHOOK_SECRET"}},
		{name: "no GitLab URL", args: lo(), env: map[string]string{"POLICE_GITLAB_URL": "", "CI_SERVER_URL": ""},
			errHas: []string{"POLICE_GITLAB_URL"}},
		{name: "no GitLab token", args: lo(), env: map[string]string{"POLICE_GITLAB_TOKEN": ""},
			errHas: []string{"POLICE_GITLAB_TOKEN"}},
		{name: "GitLab token with a space", args: lo(), env: map[string]string{"POLICE_GITLAB_TOKEN": secretToken[:8] + " " + secretToken[8:]},
			errHas: []string{"token"}},
		{name: "no model URL", args: lo(), env: map[string]string{"POLICE_MODEL_URL": ""}, errHas: []string{"POLICE_MODEL_URL"}},
		{name: "no model name", args: lo(), env: map[string]string{"POLICE_MODEL": ""}, errHas: []string{"POLICE_MODEL"}},
		{name: "concurrency 0", args: lo("--concurrency", "0"),
			errHas: []string{"--concurrency"}, notHas: []string{`"0"`, "POLICE_MODEL_CONCURRENCY"}},
		{name: "concurrency -1", args: lo("--concurrency", "-1"),
			errHas: []string{"--concurrency"}, notHas: []string{"-1", "POLICE_MODEL_CONCURRENCY"}},
		{name: "concurrency not a number", args: lo("--concurrency", "abc"),
			errHas: []string{"--concurrency"}, notHas: []string{"abc", "POLICE_MODEL_CONCURRENCY"}},
		{name: "concurrency a fraction", args: lo("--concurrency=1.5"),
			errHas: []string{"--concurrency"}, notHas: []string{"1.5", "POLICE_MODEL_CONCURRENCY"}},
		{name: "POLICE_MODEL_CONCURRENCY 0", args: lo(), env: map[string]string{"POLICE_MODEL_CONCURRENCY": "0"},
			errHas: []string{"POLICE_MODEL_CONCURRENCY"}, notHas: []string{`"0"`, "--concurrency"}},
		{name: "POLICE_MODEL_CONCURRENCY not a number", args: lo(), env: map[string]string{"POLICE_MODEL_CONCURRENCY": "lots"},
			errHas: []string{"POLICE_MODEL_CONCURRENCY"}, notHas: []string{"lots", "--concurrency"}},
		{name: "listen without a port", args: []string{"--listen", "police-host"},
			errHas: []string{"--listen"}, notHas: []string{"police-host", "POLICE_LISTEN"}},
		{name: "listen with two ports", args: []string{"--listen", "police-host:80:80"},
			errHas: []string{"--listen"}, notHas: []string{"police-host", "POLICE_LISTEN"}},
		{name: "listen with a port over 65535", args: []string{"--listen", ":654321"},
			errHas: []string{"--listen"}, notHas: []string{"654321", "POLICE_LISTEN"}},
		{name: "POLICE_LISTEN without a port", env: map[string]string{"POLICE_LISTEN": "police-host"},
			errHas: []string{"POLICE_LISTEN"}, notHas: []string{"police-host", "--listen"}},
		// The message is review's, which shows the value.
		{name: "bad timeout", args: lo("--timeout", "soon"), errHas: []string{"--timeout", "soon"}},
		{name: "bad POLICE_TIMEOUT", args: lo(), env: map[string]string{"POLICE_TIMEOUT": "-5m"}, errHas: []string{"--timeout"}},
		{name: "missing CA bundle", args: lo(), env: map[string]string{"POLICE_CA_BUNDLE": missing},
			errHas: []string{"POLICE_CA_BUNDLE"}},
		{name: "extra argument", args: lo("extra"), errHas: []string{"takes no arguments"}},
		// The secret comes from the environment only, never from a flag.
		{name: "secret flag", args: lo("--webhook-secret", hookSecret), stderrHas: "flag provided but not defined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Nothing may be contacted: every mistake is found before serve starts.
			serveEnv(t, "http://127.0.0.1:1", "http://127.0.0.1:1/v1")
			t.Setenv("POLICE_GITLAB_TOKEN", secretToken)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			// A setting wrongly accepted would serve until this ends.
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			var stdout, stderr syncBuffer
			err := run(ctx, append([]string{"serve"}, tt.args...), strings.NewReader(""), &stdout, &stderr)
			if !errors.Is(err, errUsage) {
				t.Fatalf("err = %v, want an error wrapping errUsage\nstderr:\n%s", err, stderr.String())
			}
			for _, want := range tt.errHas {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %q, want it to name %q", err, want)
				}
			}
			for _, leak := range append(tt.notHas, hookSecret, secretToken[8:]) {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("err = %q holds %q", err, leak)
				}
			}
			if !strings.Contains(stderr.String(), tt.stderrHas) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.stderrHas)
			}
			if got := stderr.String(); strings.Contains(got, hookSecret) || strings.Contains(got, secretToken[8:]) {
				t.Errorf("stderr holds the secret or the token:\n%s", got)
			}
			if stdout.String() != "" {
				t.Errorf("stdout = %q, want nothing", stdout.String())
			}
		})
	}
}

// TestServePortInUse checks that an address serve can't listen on is exit code
// 1, not 2, and that every setting is checked before serve tries it.
func TestServePortInUse(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string // set after serveEnv
		wantUsage string            // the setting a usage error names; "" for a plain error
	}{
		{name: "port in use"},
		{name: "port in use and no model name", env: map[string]string{"POLICE_MODEL": ""}, wantUsage: "POLICE_MODEL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", loopback)
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			serveEnv(t, "http://127.0.0.1:1", "http://127.0.0.1:1/v1")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			var stderr syncBuffer
			err = run(ctx, []string{"serve", "--listen", ln.Addr().String()}, strings.NewReader(""), io.Discard, &stderr)
			switch {
			case err == nil:
				t.Fatalf("no error\nstderr:\n%s", stderr.String())
			case tt.wantUsage == "" && errors.Is(err, errUsage):
				t.Errorf("err = %v wraps errUsage; want exit code 1, not 2", err)
			case tt.wantUsage != "" && (!errors.Is(err, errUsage) || !strings.Contains(err.Error(), tt.wantUsage)):
				t.Errorf("err = %v, want a usage error naming %s, found before listening", err, tt.wantUsage)
			}
			if strings.Contains(err.Error(), hookSecret) || strings.Contains(stderr.String(), hookSecret) {
				t.Errorf("the error or the log holds the secret: %v\n%s", err, stderr.String())
			}
		})
	}
}

// TestServeEarlyErrorStopsWorkers checks that serve shuts its workers down when
// it gives up before serving; synctest fails on goroutines left blocked.
func TestServeEarlyErrorStopsWorkers(t *testing.T) {
	tests := []struct {
		name      string
		secret    string
		portInUse bool
		wantUsage bool
	}{
		{name: "secret ending in a space", secret: hookSecret + " ", wantUsage: true},
		{name: "port in use", secret: hookSecret, portInUse: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serveEnv(t, "http://127.0.0.1:1", "http://127.0.0.1:1/v1")
			t.Setenv("POLICE_WEBHOOK_SECRET", tt.secret)
			addr := loopback
			if tt.portInUse {
				ln, err := net.Listen("tcp", loopback)
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				addr = ln.Addr().String()
			}
			synctest.Test(t, func(t *testing.T) {
				err := run(t.Context(), []string{"serve", "--listen", addr, "--concurrency", "3"}, strings.NewReader(""), io.Discard, io.Discard)
				if err == nil || errors.Is(err, errUsage) != tt.wantUsage {
					t.Errorf("err = %v, want an error that is a usage error: %v", err, tt.wantUsage)
				}
			})
		})
	}
}

// TestServeFlagsBeatEnv checks that each flag wins over its variable, even a
// bad one, and that the variables work on their own.
func TestServeFlagsBeatEnv(t *testing.T) {
	tests := []struct {
		name string
		args []string
		env  map[string]string // set after serveEnv
	}{
		{name: "--listen beats POLICE_LISTEN", args: []string{"--listen", loopback},
			env: map[string]string{"POLICE_LISTEN": "police-host"}},
		// Without it, serve would listen on :8080 on every interface.
		{name: "POLICE_LISTEN", env: map[string]string{"POLICE_LISTEN": loopback}},
		{name: "--concurrency beats POLICE_MODEL_CONCURRENCY", args: []string{"--listen", loopback, "--concurrency", "2"},
			env: map[string]string{"POLICE_MODEL_CONCURRENCY": "lots"}},
		{name: "--timeout beats POLICE_TIMEOUT", args: []string{"--listen", loopback, "--timeout", "1m"},
			env: map[string]string{"POLICE_TIMEOUT": "soon"}},
		// openai.New refuses ftp://, so a flag that lost would exit 2; TestServeEndToEnd pins --model.
		{name: "--model-url and --model beat their variables", args: []string{"--listen", loopback,
			"--model-url", "http://127.0.0.1:1/v1", "--model", "m"}, env: map[string]string{"POLICE_MODEL_URL": "ftp://x", "POLICE_MODEL": "env-model"}},
		{name: "CI_SERVER_URL", args: []string{"--listen", loopback},
			env: map[string]string{"POLICE_GITLAB_URL": "", "CI_SERVER_URL": "http://127.0.0.1:1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serveEnv(t, "http://127.0.0.1:1", "http://127.0.0.1:1/v1")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			sv := startServe(t, tt.args...)
			if host, port, _ := net.SplitHostPort(sv.addr); host != "127.0.0.1" || port == "0" || port == "8080" {
				t.Errorf("listening on %s, want a free port on 127.0.0.1", sv.addr)
			}
			res, err := hookClient.Get("http://" + sv.addr + "/healthz")
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Errorf("GET /healthz: %d, want 200", res.StatusCode)
			}
			sv.stop()
			if err := sv.wait(t, waitLimit); err != nil {
				t.Errorf("serve returned %v, want nil", err)
			}
		})
	}
}

// TestServeRoutes checks what serve answers on each route: the health check,
// the webhook through its handler, and 404 or 405 for anything else.
func TestServeRoutes(t *testing.T) {
	serveEnv(t, "http://127.0.0.1:1", unusedModel(t))
	sv := startServe(t, "--listen", loopback)

	tests := []struct {
		name, method, path string
		token, event       string // for the webhook
		want               int
		wantBody           string // checked when the test sets wantBody or bodyEmpty
		bodyEmpty          bool
	}{
		{name: "health check", method: http.MethodGet, path: "/healthz", want: http.StatusOK, wantBody: "ok\n"},
		{name: "health check HEAD", method: http.MethodHead, path: "/healthz", want: http.StatusOK, bodyEmpty: true},
		{name: "health check POST", method: http.MethodPost, path: "/healthz", want: http.StatusMethodNotAllowed},
		{name: "webhook GET", method: http.MethodGet, path: "/webhooks/gitlab", want: http.StatusMethodNotAllowed},
		{name: "webhook PUT", method: http.MethodPut, path: "/webhooks/gitlab", want: http.StatusMethodNotAllowed},
		{name: "unknown path", method: http.MethodGet, path: "/nope", want: http.StatusNotFound},
		{name: "root", method: http.MethodGet, path: "/", want: http.StatusNotFound},
		{name: "webhook with a wrong token", method: http.MethodPost, path: "/webhooks/gitlab",
			token: "not-the-secret-7c2e", event: mrHook, want: http.StatusUnauthorized},
		{name: "webhook with no token", method: http.MethodPost, path: "/webhooks/gitlab", event: mrHook, want: http.StatusUnauthorized},
		// The secret reaches the handler, which answers an event it doesn't read with 200.
		{name: "webhook with the secret", method: http.MethodPost, path: "/webhooks/gitlab",
			token: hookSecret, event: "Push Hook", want: http.StatusOK},
		// Only the exact path reaches the handler, not a subtree around it.
		{name: "below the webhook", method: http.MethodPost, path: "/webhooks/gitlab/extra",
			token: hookSecret, event: "Push Hook", want: http.StatusNotFound},
		{name: "beside the webhook", method: http.MethodPost, path: "/webhooks/other",
			token: hookSecret, event: "Push Hook", want: http.StatusNotFound},
	}
	// A redirect followed would hide a route registered at the wrong path.
	direct := &http.Client{Timeout: waitLimit, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(tt.method, "http://"+sv.addr+tt.path, bytes.NewReader(mrEvent(1, "open", shopHead(1), "")))
			if err != nil {
				t.Fatal(err)
			}
			if tt.token != "" {
				req.Header.Set("X-Gitlab-Token", tt.token)
			}
			if tt.event != "" {
				req.Header.Set("X-Gitlab-Event", tt.event)
			}
			res, err := direct.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != tt.want {
				t.Errorf("%s %s: %d, want %d", tt.method, tt.path, res.StatusCode, tt.want)
			}
			if (tt.wantBody != "" || tt.bodyEmpty) && string(body) != tt.wantBody {
				t.Errorf("%s %s: body %q, want %q", tt.method, tt.path, body, tt.wantBody)
			}
			if bytes.Contains(body, []byte(hookSecret)) {
				t.Errorf("%s %s: the answer holds the secret", tt.method, tt.path)
			}
		})
	}

	log := sv.log.String()
	if !strings.Contains(log, "rejected a webhook") {
		t.Errorf("the log doesn't show the refused webhooks:\n%s", log)
	}
	if strings.Contains(log, hookSecret) || strings.Contains(log, "not-the-secret") {
		t.Errorf("the log holds a token:\n%s", log)
	}
	checkTimestamps(t, log)
}

// TestServeEndToEnd checks 5 merge requests opened at once with --concurrency 2,
// then a re-push of one with the same diff.
func TestServeEndToEnd(t *testing.T) {
	s := gitlabtest.New(t)
	for iid := 1; iid <= 5; iid++ {
		addShopMR(s, iid, false, "")
	}
	m := newHeldModel(t, untilPeak(2, 50*time.Millisecond))
	serveEnv(t, s.URL(), m.url)
	// The flags must win over the variables: 2 reviews at once, and the summary naming m.
	t.Setenv("POLICE_MODEL_CONCURRENCY", "1")
	t.Setenv("POLICE_MODEL", "env-model")
	sv := startServe(t, "--listen", loopback, "--concurrency", "2", "--model", "m")

	var wg sync.WaitGroup
	statuses := make([]int, 5)
	for i := range statuses {
		wg.Go(func() {
			statuses[i] = postHook(t, sv.addr, mrHook, hookSecret, mrEvent(i+1, "open", shopHead(i+1), ""))
		})
	}
	wg.Wait()
	for i, got := range statuses {
		if got != http.StatusAccepted {
			t.Errorf("open event for !%d: %d, want 202", i+1, got)
		}
	}

	waitFor(t, "5 summaries", func() bool {
		n := 0
		for iid := 1; iid <= 5; iid++ {
			if summaryOf(s, iid) != "" {
				n++
			}
		}
		return n == 5
	})
	for iid := 1; iid <= 5; iid++ {
		if body := checkSummary(t, s, shop, iid, "1 new comment", shopHead(iid)[:8], "`m`"); strings.Contains(body, "env-model") {
			t.Errorf("!%d: the summary names POLICE_MODEL's model, want --model's:\n%s", iid, body)
		}
		inline, _ := postedNotes(s, shop, iid)
		if len(inline) != 1 || inline[0].Position.NewPath != fmt.Sprintf("cart%d.go", iid) || inline[0].Position.HeadSHA != shopHead(iid) {
			t.Errorf("!%d: inline comments %+v, want one on cart%d.go at its head", iid, inline, iid)
		}
	}
	if _, peak, total := m.counts(); peak != 2 || total != 5 {
		t.Errorf("%d model calls, at most %d at once; want 5, and 2 at once with --concurrency 2", total, peak)
	}

	// A push of the same diff: its comment is already there, so only the summary changes.
	oldHead := shopHead(3)
	newHead := s.Push(shop, 3, gitlabtest.FilesFromGitDiff(cartDiff(3)))
	if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(3, "update", newHead, oldHead)); got != http.StatusAccepted {
		t.Fatalf("push event: %d, want 202", got)
	}
	waitFor(t, "the summary of !3 to be updated", func() bool {
		return strings.Contains(summaryOf(s, 3), "1 already on this merge request")
	})
	body := checkSummary(t, s, shop, 3, newHead[:8])
	if strings.Contains(body, oldHead[:8]) {
		t.Errorf("the updated summary still names the old head %s:\n%s", oldHead[:8], body)
	}
	if inline, _ := postedNotes(s, shop, 3); len(inline) != 1 || inline[0].Position.HeadSHA != oldHead {
		t.Errorf("!3: inline comments %+v, want only the first one", inline)
	}
	if n := s.Count(http.MethodPost, "/discussions"); n != 5 {
		t.Errorf("%d comments posted in all, want 5: the re-push must add none", n)
	}
	if n := s.Count(http.MethodPost, "/notes"); n != 5 {
		t.Errorf("%d summaries posted in all, want 5: the re-push must update its summary", n)
	}
	if n := s.Count(http.MethodPut, ""); n != 1 {
		t.Errorf("%d updates, want the one summary updated once", n)
	}
	if _, _, total := m.counts(); total != 6 {
		t.Errorf("%d model calls, want 6", total)
	}

	log := sv.log.String()
	checkTimestamps(t, log)
	if strings.Contains(log, hookSecret) || strings.Contains(log, gitlabtest.Token) {
		t.Errorf("the log holds the secret or the GitLab token:\n%s", log)
	}
}

// TestServeConcurrency checks where the number of reviews run at once comes
// from when --concurrency isn't given.
func TestServeConcurrency(t *testing.T) {
	tests := []struct {
		name string
		env  string // POLICE_MODEL_CONCURRENCY
		mrs  int
		hold holdFunc
		want int // the most model calls at once
	}{
		// Each call is held long enough for a second to overlap it if one could.
		{name: "default", mrs: 2, hold: untilPeak(1, 100*time.Millisecond), want: 1},
		{name: "POLICE_MODEL_CONCURRENCY", env: "2", mrs: 3, hold: untilPeak(2, 50*time.Millisecond), want: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := gitlabtest.New(t)
			for iid := 1; iid <= tt.mrs; iid++ {
				addShopMR(s, iid, false, "")
			}
			m := newHeldModel(t, tt.hold)
			serveEnv(t, s.URL(), m.url)
			t.Setenv("POLICE_MODEL_CONCURRENCY", tt.env)
			sv := startServe(t, "--listen", loopback)

			var wg sync.WaitGroup
			for iid := 1; iid <= tt.mrs; iid++ {
				wg.Go(func() {
					if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(iid, "open", shopHead(iid), "")); got != http.StatusAccepted {
						t.Errorf("open event for !%d: %d, want 202", iid, got)
					}
				})
			}
			wg.Wait()
			waitFor(t, "every summary", func() bool {
				for iid := 1; iid <= tt.mrs; iid++ {
					if summaryOf(s, iid) == "" {
						return false
					}
				}
				return true
			})
			if _, peak, total := m.counts(); peak != tt.want || total != tt.mrs {
				t.Errorf("%d model calls, at most %d at once; want %d, and %d at once", total, peak, tt.mrs, tt.want)
			}
		})
	}
}

// TestServeSupersede checks that a push during a review stops that review from
// posting anything, and that the next review posts for the new head.
func TestServeSupersede(t *testing.T) {
	tests := []struct {
		name string
		args []string // after --listen
	}{
		{name: "no time limit"},
		// The limit's ctx must still carry the push's cancel.
		{name: "with --timeout", args: []string{"--timeout", "1m"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := gitlabtest.New(t)
			addShopMR(s, 1, false, "")
			release := make(chan struct{})
			// The first review waits in the model until the push has been accepted.
			m := newHeldModel(t, func(m *heldModel, r *http.Request, n int, _ string) {
				if n > 1 {
					return
				}
				select {
				case <-release:
				case <-r.Context().Done():
				case <-m.closed:
				}
			})
			serveEnv(t, s.URL(), m.url)
			sv := startServe(t, append([]string{"--listen", loopback}, tt.args...)...)

			oldHead := shopHead(1)
			if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(1, "open", oldHead, "")); got != http.StatusAccepted {
				t.Fatalf("open event: %d, want 202", got)
			}
			waitFor(t, "the first review to reach the model", func() bool {
				inFlight, _, _ := m.counts()
				return inFlight == 1
			})
			newHead := s.Push(shop, 1, gitlabtest.FilesFromGitDiff(strings.ReplaceAll(cartDiff(1), "var x", "var total")))
			if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(1, "update", newHead, oldHead)); got != http.StatusAccepted {
				t.Fatalf("push event: %d, want 202", got)
			}
			close(release)

			// Reviews of one merge request run one at a time, so the first is over once the second posts.
			waitFor(t, "a summary", func() bool { return summaryOf(s, 1) != "" })
			body := checkSummary(t, s, shop, 1, "1 new comment", newHead[:8])
			if strings.Contains(body, oldHead[:8]) {
				t.Errorf("the summary names the old head %s:\n%s", oldHead[:8], body)
			}
			inline, _ := postedNotes(s, shop, 1)
			if len(inline) != 1 || inline[0].Position.HeadSHA != newHead {
				t.Errorf("inline comments %+v, want one at the new head %s", inline, newHead)
			}
			// Only the second review wrote: one comment and one summary, never an update.
			if n := s.Count(http.MethodPost, "/discussions"); n != 1 {
				t.Errorf("%d comments posted, want 1", n)
			}
			if n := s.Count(http.MethodPost, "/notes"); n != 1 {
				t.Errorf("%d summaries posted, want 1", n)
			}
			if n := s.Count(http.MethodPut, ""); n != 0 {
				t.Errorf("%d updates, want none: the first review must post no summary", n)
			}
			if _, _, total := m.counts(); total != 2 {
				t.Errorf("%d model calls, want 2", total)
			}
			if log := sv.log.String(); !strings.Contains(log, "superseded") {
				t.Errorf("the log doesn't say the first review was superseded:\n%s", log)
			}
		})
	}
}

// TestServeCommandReviewsDraft checks that a draft is left alone when opened,
// as .police.yml's skip_drafts says by default, and reviewed on /police review.
func TestServeCommandReviewsDraft(t *testing.T) {
	s := gitlabtest.New(t)
	addShopMR(s, 1, true, "")
	m := newHeldModel(t, nil)
	serveEnv(t, s.URL(), m.url)
	sv := startServe(t, "--listen", loopback)
	head := shopHead(1)

	if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(1, "open", head, "")); got != http.StatusAccepted {
		t.Fatalf("open event: %d, want 202", got)
	}
	// The line must name the merge request, as concurrent reviews' lines interleave.
	waitFor(t, "the draft to be skipped", func() bool {
		for line := range strings.Lines(sv.log.String()) {
			if strings.Contains(line, `msg="not reviewing: the merge request is a draft"`) && strings.Contains(line, " mr=group/shop!1") {
				return true
			}
		}
		return false
	})
	if n := writes(s); n != 0 {
		t.Errorf("%d writes to GitLab for a draft, want none", n)
	}
	if _, _, total := m.counts(); total != 0 {
		t.Errorf("%d model calls for a draft, want none", total)
	}

	if got := postHook(t, sv.addr, noteHook, hookSecret, noteEvent(1, head, "/police review")); got != http.StatusAccepted {
		t.Fatalf("/police review: %d, want 202", got)
	}
	waitFor(t, "a summary", func() bool { return summaryOf(s, 1) != "" })
	checkSummary(t, s, shop, 1, "1 new comment")
	if inline, _ := postedNotes(s, shop, 1); len(inline) != 1 {
		t.Errorf("%d inline comments, want 1", len(inline))
	}
}

// TestServeTimeout checks that --timeout or POLICE_TIMEOUT limits each review:
// one held by the model posts a "Stopped early" summary, and serve keeps going.
func TestServeTimeout(t *testing.T) {
	tests := []struct {
		name string
		args []string
		env  string // POLICE_TIMEOUT
	}{
		{name: "--timeout", args: []string{"--listen", loopback, "--timeout", "300ms"}},
		{name: "POLICE_TIMEOUT", args: []string{"--listen", loopback}, env: "300ms"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := gitlabtest.New(t)
			addShopMR(s, 1, false, "")
			m := newHeldModel(t, untilHangUp)
			serveEnv(t, s.URL(), m.url)
			t.Setenv("POLICE_TIMEOUT", tt.env)
			sv := startServe(t, tt.args...)

			start := time.Now()
			if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(1, "open", shopHead(1), "")); got != http.StatusAccepted {
				t.Fatalf("open event: %d, want 202", got)
			}
			waitFor(t, "a summary", func() bool { return summaryOf(s, 1) != "" })
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("the summary came after %v; the 300ms limit should have stopped the review", took)
			}
			checkSummary(t, s, shop, 1, "Stopped early")
			// The outcome is logged once the summary is posted.
			waitFor(t, "the log to say the 300ms limit ran out", func() bool {
				return strings.Contains(sv.log.String(), "the timeout of 300ms ran out")
			})
			select {
			case <-sv.finished:
				t.Errorf("serve returned %v after a review timed out, want it still serving", sv.err)
			default:
			}
		})
	}
}

// TestServeShutdown checks that SIGTERM stops the listener first, lets a running
// review post its partial results, and ends with nil, so main exits 0.
func TestServeShutdown(t *testing.T) {
	tests := []struct {
		name string
		args []string // after --listen
	}{
		{name: "no time limit"},
		// The limit's ctx must still carry the shutdown's cancel.
		{name: "with --timeout", args: []string{"--timeout", "1m"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gl := gitlabtest.New(t)
			addShopMR(gl, 1, false, strings.ReplaceAll(oneFile, "a.go", "held.go"))
			// The summary's POST waits until the test lets it go, so the test can
			// look at the listener while the review is still posting.
			gate, arrived := make(chan struct{}), make(chan struct{}, 1)
			var once sync.Once
			letGo := func() { once.Do(func() { close(gate) }) }
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/notes") {
					select {
					case arrived <- struct{}{}:
					default:
					}
					select {
					case <-gate:
					case <-r.Context().Done():
					}
				}
				gl.ServeHTTP(w, r)
			}))
			t.Cleanup(front.Close)
			// cart1.go is answered; held.go waits until the review is cancelled.
			m := newHeldModel(t, func(m *heldModel, r *http.Request, n int, prompt string) {
				if strings.Contains(prompt, "held.go") {
					untilHangUp(m, r, n, prompt)
				}
			})
			serveEnv(t, front.URL, m.url)
			sv := startServe(t, append([]string{"--listen", loopback}, tt.args...)...)
			t.Cleanup(letGo) // runs before serve's cleanup, so a failure can't leave the review stuck

			if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(1, "open", shopHead(1), "")); got != http.StatusAccepted {
				t.Fatalf("open event: %d, want 202", got)
			}
			waitFor(t, "cart1.go answered and held.go held", func() bool {
				inFlight, _, total := m.counts()
				return total == 2 && inFlight == 1
			})
			sv.stop()
			select {
			case <-arrived:
			case <-time.After(waitLimit):
				t.Fatal("no summary posted after the cancel")
			}
			waitFor(t, "new connections to be refused while the review still posts", func() bool { return refused(sv.addr) })
			letGo()

			if err := sv.wait(t, waitLimit); err != nil {
				t.Errorf("serve returned %v, want nil (exit code 0)", err)
			}
			checkSummary(t, gl, shop, 1, "Stopped early", "1 new comment")
			if inline, _ := postedNotes(gl, shop, 1); len(inline) != 1 || inline[0].Position.NewPath != "cart1.go" {
				t.Errorf("inline comments %+v, want the one on cart1.go", inline)
			}
			if !refused(sv.addr) {
				t.Errorf("%s still takes connections after serve returned", sv.addr)
			}
			checkTimestamps(t, sv.log.String())
		})
	}
}

// TestServeShutdownGraceRunsOut checks that a review still running when the
// grace ends makes serve return an error, so main exits 1, soon after it.
func TestServeShutdownGraceRunsOut(t *testing.T) {
	saved := serveReviewGrace
	serveReviewGrace = 300 * time.Millisecond
	t.Cleanup(func() { serveReviewGrace = saved })
	s := gitlabtest.New(t)
	addShopMR(s, 1, false, "")
	// The summary's POST never answers, so the review outlasts the grace.
	s.Queue(http.MethodPost, "/notes", gitlabtest.Response{Hang: true})
	m := newHeldModel(t, untilHangUp)
	serveEnv(t, s.URL(), m.url)
	sv := startServe(t, "--listen", loopback)

	if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(1, "open", shopHead(1), "")); got != http.StatusAccepted {
		t.Fatalf("open event: %d, want 202", got)
	}
	waitFor(t, "the review to reach the model", func() bool {
		inFlight, _, _ := m.counts()
		return inFlight == 1
	})
	start := time.Now()
	sv.stop()
	err := sv.wait(t, waitLimit)
	took := time.Since(start)
	if err == nil || errors.Is(err, errUsage) {
		t.Fatalf("serve returned %v, want an error that is not a usage error (exit code 1)", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want it to say the grace ran out (context.DeadlineExceeded)", err)
	}
	if took < 250*time.Millisecond || took > 3*time.Second {
		t.Errorf("serve returned %v after the cancel, want about the 300ms grace", took)
	}
	if !refused(sv.addr) {
		t.Errorf("%s still takes connections after serve returned", sv.addr)
	}
}

// TestServeHTTPGraceRunsOut checks that a request still being read when the
// HTTP grace ends makes serve return an error, so main exits 1.
func TestServeHTTPGraceRunsOut(t *testing.T) {
	saved := serveHTTPGrace
	serveHTTPGrace = 200 * time.Millisecond
	t.Cleanup(func() { serveHTTPGrace = saved })
	serveEnv(t, "http://127.0.0.1:1", unusedModel(t))
	sv := startServe(t, "--listen", loopback)

	conn, err := net.DialTimeout("tcp", sv.addr, waitLimit)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Go's server sends 100 Continue once the handler starts reading the body,
	// which never comes, so the request is surely in flight.
	fmt.Fprintf(conn, "POST /webhooks/gitlab HTTP/1.1\r\nHost: police\r\nX-Gitlab-Token: %s\r\nX-Gitlab-Event: %s\r\n"+
		"Content-Type: application/json\r\nContent-Length: 100\r\nExpect: 100-continue\r\n\r\n", hookSecret, mrHook)
	if err := conn.SetReadDeadline(time.Now().Add(waitLimit)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	if line, err := br.ReadString('\n'); err != nil || !strings.HasPrefix(line, "HTTP/1.1 100 ") {
		t.Fatalf("read %q, %v; want 100 Continue", line, err)
	}

	start := time.Now()
	sv.stop()
	err = sv.wait(t, waitLimit)
	took := time.Since(start)
	if err == nil || errors.Is(err, errUsage) {
		t.Fatalf("serve returned %v, want an error that is not a usage error (exit code 1)", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want it to say the grace ran out (context.DeadlineExceeded)", err)
	}
	if took < 150*time.Millisecond || took > 3*time.Second {
		t.Errorf("serve returned %v after the cancel, want about the 200ms grace", took)
	}
	// srv.Close ends the request the grace couldn't wait for, so the connection is closed.
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(br); err != nil {
		t.Errorf("reading the connection after serve returned: %v, want EOF", err)
	}
}

// TestServeShutdownIdleConnection checks that a connection with no whole request,
// as a TCP health probe leaves, is closed at once rather than failing the stop.
func TestServeShutdownIdleConnection(t *testing.T) {
	tests := []struct {
		name string
		sent string // written on the connection before the stop
	}{
		{name: "no request yet"},
		{name: "part of a request header", sent: "GET /healthz HTTP/1.1\r\nHost: po"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serveEnv(t, "http://127.0.0.1:1", unusedModel(t))
			sv := startServe(t, "--listen", loopback)

			idle, err := net.DialTimeout("tcp", sv.addr, waitLimit)
			if err != nil {
				t.Fatal(err)
			}
			defer idle.Close()
			if _, err := io.WriteString(idle, tt.sent); err != nil {
				t.Fatal(err)
			}
			// The server accepts connections in order, so it has accepted idle once a
			// later connection is answered.
			once := &http.Client{Timeout: waitLimit, Transport: &http.Transport{DisableKeepAlives: true}}
			res, err := once.Get("http://" + sv.addr + "/healthz")
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()

			start := time.Now()
			sv.stop()
			err = sv.wait(t, serveHTTPGrace+5*time.Second)
			if took := time.Since(start); err != nil || took > time.Second {
				t.Errorf("serve returned %v after %v, want nil at once: the connection held no request", err, took)
			}
			if err := idle.SetReadDeadline(time.Now().Add(waitLimit)); err != nil {
				t.Fatal(err)
			}
			if _, err := idle.Read(make([]byte, 64)); errors.Is(err, os.ErrDeadlineExceeded) {
				t.Error("the server left the connection open after it stopped")
			}
		})
	}
}

// TestServeShutdownKeepAlive checks that a client's keep-alive connection from
// an earlier request doesn't hold up serve's stop or make it fail.
func TestServeShutdownKeepAlive(t *testing.T) {
	serveEnv(t, "http://127.0.0.1:1", unusedModel(t))
	sv := startServe(t, "--listen", loopback)

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Timeout: waitLimit, Transport: tr}
	var reused atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) }}
	for range 2 {
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, "http://"+sv.addr+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	// A second request on the first one's connection shows it is kept alive.
	if !reused.Load() {
		t.Fatal("the second request got a new connection, want the first one's kept alive")
	}

	start := time.Now()
	sv.stop()
	err := sv.wait(t, serveHTTPGrace+5*time.Second)
	if took := time.Since(start); err != nil || took > time.Second {
		t.Errorf("serve returned %v after %v, want nil at once with only a kept-alive connection open", err, took)
	}
}

// TestServeVerbose checks that --verbose adds the debug lines, such as the one
// for an ignored event.
func TestServeVerbose(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantDebug bool
	}{
		{name: "default", args: []string{"--listen", loopback}},
		{name: "--verbose", args: []string{"--listen", loopback, "--verbose"}, wantDebug: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serveEnv(t, "http://127.0.0.1:1", unusedModel(t))
			sv := startServe(t, tt.args...)
			if got := postHook(t, sv.addr, "Push Hook", hookSecret, []byte("{}")); got != http.StatusOK {
				t.Fatalf("Push Hook: %d, want 200", got)
			}
			// The handler logs before it answers, so the line is there by now.
			log := sv.log.String()
			if got := strings.Contains(log, `level=DEBUG msg="ignored a webhook"`); got != tt.wantDebug {
				t.Errorf("debug line logged: %v, want %v:\n%s", got, tt.wantDebug, log)
			}
		})
	}
}

// TestServeCABundle checks that with POLICE_CA_BUNDLE, serve reaches both a
// GitLab and a model behind a private CA.
func TestServeCABundle(t *testing.T) {
	s := gitlabtest.New(t)
	addShopMR(s, 1, false, "")
	gl := tlsServer(t, s)
	model, reached := tlsModel(t, finding)
	serveEnv(t, gl.URL, model.URL+"/v1")
	t.Setenv("POLICE_CA_BUNDLE", pemFile(t, gl.Certificate(), model.Certificate()))
	sv := startServe(t, "--listen", loopback)

	if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(1, "open", shopHead(1), "")); got != http.StatusAccepted {
		t.Fatalf("open event: %d, want 202", got)
	}
	waitFor(t, "a summary", func() bool { return summaryOf(s, 1) != "" })
	checkSummary(t, s, shop, 1, "1 new comment")
	if n := reached.Load(); n != 1 {
		t.Errorf("%d requests reached the model, want 1", n)
	}
}

// TestServeQueueFull checks that with 100 merge requests waiting behind a
// running review, one more is answered 200 and logged rather than queued.
func TestServeQueueFull(t *testing.T) {
	s := gitlabtest.New(t)
	addShopMR(s, 1, false, "")
	m := newHeldModel(t, untilHangUp)
	serveEnv(t, s.URL(), m.url)
	sv := startServe(t, "--listen", loopback, "--concurrency", "1")

	if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(1, "open", shopHead(1), "")); got != http.StatusAccepted {
		t.Fatalf("open event for !1: %d, want 202", got)
	}
	waitFor(t, "!1 to reach the model", func() bool {
		inFlight, _, _ := m.counts()
		return inFlight == 1
	})
	for iid := 2; iid <= 101; iid++ {
		if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(iid, "open", shopHead(iid), "")); got != http.StatusAccepted {
			t.Fatalf("open event for !%d with %d waiting: %d, want 202", iid, iid-2, got)
		}
	}
	if got := postHook(t, sv.addr, mrHook, hookSecret, mrEvent(102, "open", shopHead(102), "")); got != http.StatusOK {
		t.Errorf("open event for !102 with 100 waiting: %d, want 200 for a full queue", got)
	}
	// The handler logs before it answers, so the line is there by now.
	logged := false
	for line := range strings.Lines(sv.log.String()) {
		logged = logged || strings.Contains(line, "not queued") && strings.Contains(line, " mr=group/shop!102")
	}
	if !logged {
		t.Errorf("no log line says !102 was not queued:\n%s", sv.log)
	}
}

// TestServeHeaderLimit checks that a request header over the 64 KiB limit gets
// 431, and that the server keeps serving.
func TestServeHeaderLimit(t *testing.T) {
	serveEnv(t, "http://127.0.0.1:1", unusedModel(t))
	sv := startServe(t, "--listen", loopback)

	conn, err := net.DialTimeout("tcp", sv.addr, waitLimit)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Written apart from the read: the server answers before it has read it all.
	go fmt.Fprintf(conn, "GET /healthz HTTP/1.1\r\nHost: police\r\nX-Big: %s\r\n\r\n", strings.Repeat("a", 100<<10))
	if err := conn.SetReadDeadline(time.Now().Add(waitLimit)); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(conn).ReadString('\n'); err != nil || !strings.HasPrefix(line, "HTTP/1.1 431 ") {
		t.Errorf("read %q, %v; want 431 for a 100 KiB header", line, err)
	}

	res, err := hookClient.Get("http://" + sv.addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("GET /healthz afterwards: %d, want 200", res.StatusCode)
	}
}

// TestListenAddr checks where the address comes from and which ports it takes.
func TestListenAddr(t *testing.T) {
	tests := []struct {
		name, flag, env string // env is POLICE_LISTEN
		want            string
		wantErr         string // the setting a usage error names; "" for none
	}{
		{name: "default", want: ":8080"},
		{name: "POLICE_LISTEN", env: "127.0.0.1:9000", want: "127.0.0.1:9000"},
		{name: "flag beats POLICE_LISTEN", flag: ":7000", env: "127.0.0.1:9000", want: ":7000"},
		{name: "flag beats a bad POLICE_LISTEN", flag: ":7000", env: "police-host", want: ":7000"},
		{name: "highest port", flag: ":65535", want: ":65535"},
		{name: "any free port", flag: "127.0.0.1:0", want: "127.0.0.1:0"},
		{name: "IPv6", flag: "[::1]:8080", want: "[::1]:8080"},
		{name: "port over 65535", flag: ":65536", wantErr: "--listen"},
		{name: "POLICE_LISTEN port over 65535", env: ":65536", wantErr: "POLICE_LISTEN"},
		{name: "negative port", flag: ":-1", wantErr: "--listen"},
		{name: "no port", flag: "police-host", wantErr: "--listen"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("POLICE_LISTEN", tt.env)
			got, err := listenAddr(tt.flag)
			if tt.wantErr == "" {
				if err != nil || got != tt.want {
					t.Errorf("listenAddr(%q) = %q, %v; want %q", tt.flag, got, err, tt.want)
				}
				return
			}
			if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("listenAddr(%q) = %q, %v; want a usage error naming %s", tt.flag, got, err, tt.wantErr)
			}
			if bad := tt.flag + tt.env; strings.Contains(err.Error(), bad) {
				t.Errorf("err = %v holds the value %q", err, bad)
			}
		})
	}
}

// TestWorkerCount checks where the number of workers comes from and which
// numbers it takes. Through serve, a huge number would start that many workers.
func TestWorkerCount(t *testing.T) {
	tests := []struct {
		name, flag, env string // env is POLICE_MODEL_CONCURRENCY
		want            int
		wantErr         string // the setting a usage error names; "" for none
	}{
		{name: "default", want: 1},
		{name: "POLICE_MODEL_CONCURRENCY", env: "4", want: 4},
		{name: "flag beats the variable", flag: "3", env: "4", want: 3},
		{name: "flag beats a bad variable", flag: "2", env: "lots", want: 2},
		{name: "too big for an int", flag: "99999999999999999999", wantErr: "--concurrency"},
		{name: "variable too big for an int", env: "99999999999999999999", wantErr: "POLICE_MODEL_CONCURRENCY"},
		{name: "zero", flag: "0", wantErr: "--concurrency"},
		{name: "variable negative", env: "-3", wantErr: "POLICE_MODEL_CONCURRENCY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("POLICE_MODEL_CONCURRENCY", tt.env)
			got, err := workerCount(tt.flag)
			if tt.wantErr == "" {
				if err != nil || got != tt.want {
					t.Errorf("workerCount(%q) = %d, %v; want %d", tt.flag, got, err, tt.want)
				}
				return
			}
			if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("workerCount(%q) = %d, %v; want a usage error naming %s", tt.flag, got, err, tt.wantErr)
			}
			if bad := tt.flag + tt.env; strings.Contains(err.Error(), bad) {
				t.Errorf("err = %v holds the value %q", err, bad)
			}
		})
	}
}

// TestFreshConns checks that closeAll closes the connections still new, and
// any new one after it, but leaves a connection that has sent a request.
func TestFreshConns(t *testing.T) {
	f := &freshConns{conns: make(map[net.Conn]struct{})}
	fresh, freshPeer := net.Pipe()
	active, activePeer := net.Pipe()
	defer active.Close()
	defer activePeer.Close()
	f.track(fresh, http.StateNew)
	f.track(active, http.StateNew)
	f.track(active, http.StateActive)
	f.closeAll()
	late, latePeer := net.Pipe()
	f.track(late, http.StateNew)

	for name, peer := range map[string]net.Conn{"new": freshPeer, "accepted after closeAll": latePeer} {
		// It fails once the far end is closed; otherwise it keeps the read from hanging.
		_ = peer.SetReadDeadline(time.Now().Add(waitLimit))
		if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Errorf("the %s connection's peer read %v, want io.EOF: it should be closed", name, err)
		}
	}
	// A write reaching the peer shows the active connection is still open.
	go active.Write([]byte("x"))
	if err := activePeer.SetReadDeadline(time.Now().Add(waitLimit)); err != nil {
		t.Fatal(err)
	}
	if n, err := activePeer.Read(make([]byte, 1)); n != 1 || err != nil {
		t.Errorf("the active connection's peer read %d bytes, %v; want it still open", n, err)
	}
}

// TestNewHTTPServer checks the limits that stop a slow or hostile sender from
// holding a connection or much memory, and where the server's own errors go.
func TestNewHTTPServer(t *testing.T) {
	var logged syncBuffer
	h := http.NewServeMux()
	srv := newHTTPServer(h, newServeLogger(&logged, false))

	if srv.Handler != h {
		t.Errorf("Handler = %v, want the one given", srv.Handler)
	}
	for _, c := range []struct {
		name      string
		got, want time.Duration
	}{
		{"ReadHeaderTimeout", srv.ReadHeaderTimeout, 10 * time.Second},
		{"ReadTimeout", srv.ReadTimeout, 30 * time.Second},
		{"WriteTimeout", srv.WriteTimeout, 30 * time.Second},
		{"IdleTimeout", srv.IdleTimeout, 2 * time.Minute},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if srv.MaxHeaderBytes != 64<<10 {
		t.Errorf("MaxHeaderBytes = %d, want %d", srv.MaxHeaderBytes, 64<<10)
	}
	if srv.ConnState == nil {
		t.Error("ConnState is nil, want the hook that closes new connections at shutdown")
	}
	if srv.ErrorLog == nil {
		t.Fatal("ErrorLog is nil, want serve's log")
	}
	srv.ErrorLog.Print("http: TLS handshake error from 192.0.2.1:1234: EOF")
	if got := logged.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "TLS handshake error") {
		t.Errorf("the server's error went to %q, want a WARN line in serve's log", got)
	}
	checkTimestamps(t, logged.String())
}

// errAcceptBroken is a permanent Accept failure, which Serve doesn't retry.
var errAcceptBroken = errors.New("accept: listener broken")

// brokenListener fails every Accept with errAcceptBroken.
type brokenListener struct{}

func (brokenListener) Accept() (net.Conn, error) { return nil, errAcceptBroken }
func (brokenListener) Close() error              { return nil }
func (brokenListener) Addr() net.Addr            { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// TestServeOnAcceptFails checks that when the listener fails, serveOn returns
// its error at once, without a signal, and shuts the pool down.
func TestServeOnAcceptFails(t *testing.T) {
	log := newServeLogger(io.Discard, false)
	pool, err := queue.New(queue.Config{Workers: 2, Capacity: 1, Run: func(context.Context, queue.Job) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- serveOn(t.Context(), brokenListener{}, newHTTPServer(http.NewServeMux(), log), pool, log)
	}()

	select {
	case err := <-done:
		if !errors.Is(err, errAcceptBroken) || errors.Is(err, errUsage) {
			t.Errorf("serveOn returned %v, want the listener's error, not a usage error", err)
		}
	case <-time.After(waitLimit):
		t.Fatal("serveOn still running after its listener failed")
	}
	if pool.Enqueue(queue.Job{Ref: review.MRRef{Project: shop, IID: 1}, Head: shopHead(1), Why: "opened"}) {
		t.Error("the pool still takes jobs after serveOn returned, want it shut down")
	}
}

// TestServeHelp checks that serve -h explains the command and its settings,
// and that the top-level help lists it.
func TestServeHelp(t *testing.T) {
	stdout, stderr, err := runCmd(t, t.Context(), "", "serve", "-h")
	if err != nil || stdout != "" {
		t.Fatalf("err %v, stdout %q; want neither", err, stdout)
	}
	for _, want := range []string{"Usage: police serve", "-listen", "-concurrency", "POLICE_WEBHOOK_SECRET", "/healthz"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("help has no %q:\n%s", want, stderr)
		}
	}

	stdout, _, err = runCmd(t, t.Context(), "", "help")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s+serve\s`).MatchString(stdout) {
		t.Errorf("help lists no serve command:\n%s", stdout)
	}
}

// TestReviewLogHasNoTime checks that review's log, a command's progress
// rather than a server's, still leaves the time out now that serve's has it.
func TestReviewLogHasNoTime(t *testing.T) {
	noModelEnv(t)
	_, stderr, err := runCmd(t, t.Context(), oneFile, "review", "--model-url", fakeModel(t, finding), "--model", "m", "--verbose")
	if err != nil {
		t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
	}
	if stderr == "" {
		t.Fatal("review logged nothing")
	}
	for line := range strings.Lines(stderr) {
		if !strings.HasPrefix(line, "level=") || strings.Contains(line, "time=") {
			t.Errorf("log line %q, want it to start with level= and carry no time", line)
		}
	}
}
