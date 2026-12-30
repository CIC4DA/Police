package webhook_test

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CIC4DA/police/internal/queue"
	"github.com/CIC4DA/police/internal/review"
	"github.com/CIC4DA/police/internal/webhook"
)

const (
	secret     = "whsec-synthetic-4b1e9d27" // the handler's configured secret
	wrongToken = "not-the-secret-a83f0c51"

	mrHook               = "Merge Request Hook"
	noteHook             = "Note Hook"
	confidentialNoteHook = "Confidential Note Hook"

	maxBody = 8 << 20 // the largest body the handler accepts
)

// The fixtures' heads: headA opened !7, headB was pushed onto it, and headC is
// !9's head.
const (
	headA = "4f1d2c3b5a69788796a5b4c3d2e1f00112233445"
	headB = "8c7b6a5948372615a4b3c2d1e0f9a8b7c6d5e4f3"
	headC = "1e2d3c4b5a6978877665544332211000ffeeddcc"
)

// The merge requests the fixtures describe.
var (
	shop7    = review.MRRef{Project: "group/shop", IID: 7}
	shop9    = review.MRRef{Project: "group/shop", IID: 9}
	subShop7 = review.MRRef{Project: "group/sub/shop", IID: 7}
)

// job is what an event that changed code queues.
func job(ref review.MRRef, head, why string) *queue.Job {
	return &queue.Job{Ref: ref, Head: head, Why: why}
}

// command is what a "/police review" note queues.
func command(ref review.MRRef, head string) *queue.Job {
	return &queue.Job{Ref: ref, Head: head, Force: true, Why: "command"}
}

// fakeQueue records every job offered to it. It is safe for concurrent use.
type fakeQueue struct {
	refuse bool // answer false, as a full or closed queue does

	mu      sync.Mutex
	offered []queue.Job
}

func (q *fakeQueue) Enqueue(j queue.Job) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.offered = append(q.offered, j)
	return !q.refuse
}

func (q *fakeQueue) jobs() []queue.Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.offered)
}

// logBuffer collects a handler's log, which concurrent requests write at once.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// logger logs at every level, so no debug line escapes the checks on it.
func (l *logBuffer) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// unreadable fails the test when read, to prove a handler left a body alone.
type unreadable struct{ t *testing.T }

func (u unreadable) Read([]byte) (int, error) {
	u.t.Error("the body was read")
	return 0, io.ErrUnexpectedEOF
}

// newHandler returns a handler with the test secret that offers jobs to q. A
// nil log discards.
func newHandler(t *testing.T, q webhook.Queue, log *slog.Logger) *webhook.Handler {
	t.Helper()
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	h, err := webhook.New(webhook.Config{Secret: secret, Log: log}, q)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h
}

// newRequest builds a delivery with the headers GitLab sends. An empty event
// or token leaves that header out.
func newRequest(event, token string, body io.Reader) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/webhooks/gitlab", body)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("User-Agent", "GitLab/19.7.0")
	r.Header.Set("X-Gitlab-Instance", "https://gitlab.example")
	r.Header.Set("X-Gitlab-Webhook-UUID", "2f6b1c9e-5d4a-4b3c-8e7f-0a1b2c3d4e5f")
	r.Header.Set("X-Gitlab-Event-UUID", "9a8b7c6d-5e4f-4a3b-9c2d-1e0f9a8b7c6d")
	if event != "" {
		r.Header.Set("X-Gitlab-Event", event)
	}
	if token != "" {
		r.Header.Set("X-Gitlab-Token", token)
	}
	return r
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// deliver sends body as event, with the right token.
func deliver(h http.Handler, event string, body []byte) *httptest.ResponseRecorder {
	return serve(h, newRequest(event, secret, bytes.NewReader(body)))
}

// removed, as a value given to load, deletes the key.
type removed struct{}

// load returns testdata/name with each dotted path in set given its value, or
// deleted for removed{}. Objects missing on the way are created.
func load(t *testing.T, name string, set map[string]any) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if len(set) == 0 {
		return b
	}
	var doc map[string]any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber() // keeps IDs as written
	if err := d.Decode(&doc); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	for path, v := range set {
		keys := strings.Split(path, ".")
		obj := doc
		for _, k := range keys[:len(keys)-1] {
			next, ok := obj[k].(map[string]any)
			if !ok {
				next = map[string]any{}
				obj[k] = next
			}
			obj = next
		}
		last := keys[len(keys)-1]
		if _, ok := v.(removed); ok {
			delete(obj, last)
		} else {
			obj[last] = v
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// echoes are request inputs that no answer may repeat.
var echoes = []string{secret, wrongToken, "group/", headA, headB, headC, "/police review"}

// check asserts the answer, and that the queue was offered exactly want, or
// nothing when want is nil.
func check(t *testing.T, rec *httptest.ResponseRecorder, q *fakeQueue, status int, want *queue.Job) {
	t.Helper()
	body := rec.Body.String()
	if rec.Code != status {
		t.Errorf("status = %d, want %d; body %q", rec.Code, status, body)
	}
	if ct := rec.Result().Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
	// Stops a browser from sniffing the answer into something it would run.
	if got := rec.Result().Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if status == http.StatusAccepted && body != "queued\n" {
		t.Errorf("body = %q, want %q", body, "queued\n")
	}
	for _, s := range echoes {
		if strings.Contains(body, s) {
			t.Errorf("body %q repeats the input %q", body, s)
		}
	}
	got := q.jobs()
	if want == nil {
		if len(got) != 0 {
			t.Errorf("queued %+v, want nothing", got)
		}
		return
	}
	if len(got) != 1 || got[0] != *want {
		t.Errorf("queued %+v, want [%+v]", got, *want)
	}
}

// hookCase is one delivery of a handled event, and what it must lead to.
type hookCase struct {
	name   string
	body   []byte
	status int
	want   *queue.Job // nil: nothing is queued
}

func runHooks(t *testing.T, event string, tests []hookCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue{}
			check(t, deliver(newHandler(t, q, nil), event, tt.body), q, tt.status, tt.want)
		})
	}
}

func TestNew(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	tests := []struct {
		name    string
		cfg     webhook.Config
		q       webhook.Queue
		wantErr bool
	}{
		{"valid", webhook.Config{Secret: secret, Log: log}, &fakeQueue{refuse: true}, false},
		{"valid, with no log", webhook.Config{Secret: secret}, &fakeQueue{refuse: true}, false},
		{"no secret", webhook.Config{Log: log}, &fakeQueue{}, true},
		{"blank secret", webhook.Config{Secret: "   ", Log: log}, &fakeQueue{}, true},
		{"whitespace secret", webhook.Config{Secret: "\t\r\n", Log: log}, &fakeQueue{}, true},
		// Header values arrive trimmed, so a secret with stray whitespace could never match.
		{"secret with a trailing newline", webhook.Config{Secret: "s3cret\n", Log: log}, &fakeQueue{}, true},
		{"secret with a trailing space", webhook.Config{Secret: "s3cret ", Log: log}, &fakeQueue{}, true},
		{"secret with a leading space", webhook.Config{Secret: " s3cret", Log: log}, &fakeQueue{}, true},
		{"secret with a trailing tab", webhook.Config{Secret: "s3cret\t", Log: log}, &fakeQueue{}, true},
		{"no queue", webhook.Config{Secret: secret, Log: log}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, err := webhook.New(tt.cfg, tt.q)
			if (err != nil) != tt.wantErr {
				t.Fatalf("New: error %v, want an error: %t", err, tt.wantErr)
			}
			if err != nil {
				if h != nil {
					t.Error("New returned a handler along with its error")
				}
				if s := strings.TrimSpace(tt.cfg.Secret); s != "" && strings.Contains(err.Error(), s) {
					t.Errorf("error %q contains the secret", err)
				}
				return
			}
			// A refused job logs a warning, so this reaches the logger, nil or not.
			if rec := deliver(h, mrHook, load(t, "mr-open.json", nil)); rec.Code != http.StatusOK {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
			}
		})
	}
}

func TestBadTokenLeavesBodyUnread(t *testing.T) {
	digest := sha256.Sum256([]byte(secret))
	setToken := func(v string) func(http.Header) {
		return func(h http.Header) { h["X-Gitlab-Token"] = []string{v} }
	}
	tests := []struct {
		name string
		set  func(http.Header)
	}{
		{"no token", func(http.Header) {}},
		{"empty token", setToken("")},
		{"blank token", setToken(" ")},
		{"wrong token", setToken(wrongToken)},
		{"secret with a byte more", setToken(secret + "x")},
		{"secret without its last byte", setToken(secret[:len(secret)-1])},
		{"secret in upper case", setToken(strings.ToUpper(secret))},
		{"secret's SHA-256", setToken(hex.EncodeToString(digest[:]))},
		{"secret as a bearer token", func(h http.Header) { h.Set("Authorization", "Bearer "+secret) }},
	}
	// The token comes first for every event, or a wrong one on an unhandled
	// event would get 200 and have its body drained.
	for _, event := range []string{noteHook, mrHook, "Push Hook", ""} {
		for _, tt := range tests {
			t.Run(cmp.Or(event, "no event header")+"/"+tt.name, func(t *testing.T) {
				q := &fakeQueue{}
				r := newRequest(event, "", unreadable{t})
				tt.set(r.Header)
				check(t, serve(newHandler(t, q, nil), r), q, http.StatusUnauthorized, nil)
			})
		}
	}
}

func TestEventHeader(t *testing.T) {
	open := load(t, "mr-open.json", nil)
	tests := []struct {
		name   string
		event  []string // X-Gitlab-Event's values; nil sends no header
		body   []byte
		status int
		want   *queue.Job
	}{
		{"merge request event", []string{mrHook}, open, http.StatusAccepted, job(shop7, headA, "opened")},
		{"note event", []string{noteHook}, load(t, "note-command.json", nil), http.StatusAccepted, command(shop7, headB)},
		{"confidential note event", []string{confidentialNoteHook}, load(t, "note-command.json", nil),
			http.StatusAccepted, command(shop7, headB)},
		{"no event header", nil, open, http.StatusOK, nil},
		{"empty event header", []string{""}, open, http.StatusOK, nil},
		{"push event", []string{"Push Hook"}, open, http.StatusOK, nil},
		{"issue event", []string{"Issue Hook"}, open, http.StatusOK, nil},
		{"pipeline event", []string{"Pipeline Hook"}, open, http.StatusOK, nil},
		// System hooks deliver merge request events under their own header.
		{"system hook", []string{"System Hook"}, open, http.StatusOK, nil},
		{"merge request body as a note event", []string{noteHook}, open, http.StatusOK, nil},
		// An event that isn't handled is ignored whatever its body.
		{"push event that isn't JSON", []string{"Push Hook"}, []byte("this is not JSON"), http.StatusOK, nil},
		{"push event with an empty body", []string{"Push Hook"}, []byte{}, http.StatusOK, nil},
		{"no event header and a body that isn't JSON", nil, []byte("this is not JSON"), http.StatusOK, nil},
		{"empty event header and a truncated body", []string{""}, open[:200], http.StatusOK, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue{}
			r := newRequest("", secret, bytes.NewReader(tt.body))
			if tt.event != nil {
				r.Header["X-Gitlab-Event"] = tt.event
			}
			check(t, serve(newHandler(t, q, nil), r), q, tt.status, tt.want)
		})
	}
}

// countingBody counts the bytes read from it, and notes reaching the end.
type countingBody struct {
	r   io.Reader
	n   int
	eof bool
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += n
	if err == io.EOF {
		b.eof = true
	}
	return n, err
}

// failingBody fails every read, as a dropped connection does.
type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// An event that isn't handled gets 200 whatever its body. The body is drained
// up to the size limit, since net/http resets a sender whose large body is left
// unread, and GitLab would count that as a failed delivery.
func TestUnhandledEventIsAnswered200(t *testing.T) {
	small := load(t, "mr-open.json", nil)
	big := bytes.Repeat([]byte("x"), maxBody+1<<20)
	tests := []struct {
		name  string
		event []string // X-Gitlab-Event's values; nil sends no header
		body  []byte
		fail  bool // every read fails instead
	}{
		{"no event header", nil, small, false},
		{"empty event header", []string{""}, small, false},
		{"push event", []string{"Push Hook"}, small, false},
		{"system hook", []string{"System Hook"}, small, false},
		{"long event name", []string{strings.Repeat("E", 200)}, small, false},
		{"push event that isn't JSON", []string{"Push Hook"}, []byte("this is not JSON"), false},
		{"push event with an empty body", []string{"Push Hook"}, []byte{}, false},
		{"push event at the limit", []string{"Push Hook"}, big[:maxBody], false},
		{"push event over the limit", []string{"Push Hook"}, big, false},
		{"no event header, over the limit", nil, big, false},
		{"push event whose reads fail", []string{"Push Hook"}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue{}
			body := &countingBody{r: bytes.NewReader(tt.body)}
			r := newRequest("", secret, body)
			if tt.fail {
				r = newRequest("", secret, failingBody{})
			}
			if tt.event != nil {
				r.Header["X-Gitlab-Event"] = tt.event
			}
			check(t, serve(newHandler(t, q, nil), r), q, http.StatusOK, nil)
			switch {
			case tt.fail:
			case len(tt.body) <= maxBody && (!body.eof || body.n != len(tt.body)):
				t.Errorf("read %d of %d bytes, reaching the end: %t; want it all", body.n, len(tt.body), body.eof)
			// Finding the limit passed may take one byte more.
			case len(tt.body) > maxBody && (body.n < maxBody || body.n > maxBody+1):
				t.Errorf("read %d of %d bytes, want %d, the limit", body.n, len(tt.body), maxBody)
			}
		})
	}
}

// Over a real connection, a sender that writes its whole request before it
// reads gets its 200; net/http resets the connection instead when a body over
// 256 KiB is left unread.
func TestUnhandledEventOverTheNetwork(t *testing.T) {
	q := &fakeQueue{}
	srv := httptest.NewServer(newHandler(t, q, nil))
	t.Cleanup(srv.Close)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Fails the test rather than hanging it if the server stops reading.
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	// The largest accepted body, so even Linux's loopback buffers can't hide an undrained one.
	const size, chunk = maxBody, 32 << 10
	head := "POST /webhooks/gitlab HTTP/1.1\r\nHost: police.test\r\nContent-Type: application/json\r\n" +
		"X-Gitlab-Event: Push Hook\r\nX-Gitlab-Token: " + secret + "\r\nContent-Length: " + strconv.Itoa(size) + "\r\n\r\n"
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatal(err)
	}
	part := bytes.Repeat([]byte("x"), chunk)
	for sent := 0; sent < size; sent += chunk {
		if _, err := conn.Write(part); err != nil {
			t.Fatalf("writing the body, after %d bytes: %v", sent, err)
		}
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("reading the answer: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if got := q.jobs(); len(got) != 0 {
		t.Errorf("queued %+v, want nothing", got)
	}
}

func TestBodyLimit(t *testing.T) {
	// sized pads name's field to make the body exactly n bytes; JSON keeps
	// each "x" as one byte.
	sized := func(name, field, prefix string, n int) []byte {
		base := len(load(t, name, map[string]any{field: prefix}))
		b := load(t, name, map[string]any{field: prefix + strings.Repeat("x", n-base)})
		if len(b) != n {
			t.Fatalf("%s is %d bytes, want %d", name, len(b), n)
		}
		return b
	}
	const desc = "object_attributes.description"
	padded := append(load(t, "mr-open.json", nil), bytes.Repeat([]byte(" "), maxBody)...)
	tests := []struct {
		name   string
		event  string
		body   io.Reader
		status int
		want   *queue.Job
	}{
		{"exactly 8 MiB", mrHook, bytes.NewReader(sized("mr-open.json", desc, "", maxBody)),
			http.StatusAccepted, job(shop7, headA, "opened")},
		{"a byte over", mrHook, bytes.NewReader(sized("mr-open.json", desc, "", maxBody+1)),
			http.StatusRequestEntityTooLarge, nil},
		// With no Content-Length, only reading can find the size.
		{"a byte over, length unknown", mrHook, io.MultiReader(bytes.NewReader(sized("mr-open.json", desc, "", maxBody+1))),
			http.StatusRequestEntityTooLarge, nil},
		{"whitespace after the event", mrHook, bytes.NewReader(padded), http.StatusRequestEntityTooLarge, nil},
		// Unhandled events go unread, so their size never matters.
		{"push event a byte over", "Push Hook", bytes.NewReader(sized("mr-open.json", desc, "", maxBody+1)), http.StatusOK, nil},
		{"no event header, a byte over", "", bytes.NewReader(padded), http.StatusOK, nil},
		{"a command note a byte over", noteHook,
			bytes.NewReader(sized("note-command.json", "object_attributes.note", "/police review\n", maxBody+1)),
			http.StatusRequestEntityTooLarge, nil},
		{"a confidential command note a byte over", confidentialNoteHook,
			bytes.NewReader(sized("note-command.json", "object_attributes.note", "/police review\n", maxBody+1)),
			http.StatusRequestEntityTooLarge, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue{}
			check(t, serve(newHandler(t, q, nil), newRequest(tt.event, secret, tt.body)), q, tt.status, tt.want)
		})
	}
}

// brokenBody yields the start of a body, then fails, as a dropped connection does.
type brokenBody struct{ r io.Reader }

func (b *brokenBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestBodyCutOff(t *testing.T) {
	open, cmd := load(t, "mr-open.json", nil), load(t, "note-command.json", nil)
	tests := []struct {
		name  string
		event string
		sent  []byte // what arrives before the read fails
	}{
		{"half an event", mrHook, open[:len(open)/2]},
		{"half a command", noteHook, cmd[:len(cmd)/2]},
		// A request that fails is refused even when every byte of the event came.
		{"a whole event", mrHook, open},
		{"a whole command", noteHook, cmd},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue{}
			r := newRequest(tt.event, secret, &brokenBody{bytes.NewReader(tt.sent)})
			check(t, serve(newHandler(t, q, nil), r), q, http.StatusBadRequest, nil)
		})
	}
}

func TestRefusedJob(t *testing.T) {
	tests := []struct {
		name  string
		event string
		body  []byte
		want  queue.Job
	}{
		{"merge request event", mrHook, load(t, "mr-open.json", map[string]any{"object_attributes.iid": 4821}),
			*job(review.MRRef{Project: "group/shop", IID: 4821}, headA, "opened")},
		{"note event", noteHook, load(t, "note-command.json", map[string]any{"merge_request.iid": 4822}),
			*command(review.MRRef{Project: "group/shop", IID: 4822}, headB)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs logBuffer
			q := &fakeQueue{refuse: true}
			rec := deliver(newHandler(t, q, logs.logger()), tt.event, tt.body)
			check(t, rec, q, http.StatusOK, &tt.want)
			if !strings.Contains(strings.ToLower(rec.Body.String()), "not queued") {
				t.Errorf("body = %q, want it to say the job was not queued", rec.Body.String())
			}
			// The warning names the merge request, so someone can ask again.
			iid := strconv.Itoa(tt.want.Ref.IID)
			warned := false
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, "level=WARN") && strings.Contains(line, tt.want.Ref.Project) && strings.Contains(line, iid) {
					warned = true
				}
			}
			if !warned {
				t.Errorf("no warning names %s; log:\n%s", tt.want.Ref, logs.String())
			}
		})
	}
}

func TestLogsHoldNoSecretOrBody(t *testing.T) {
	const marker = "MARKER-7d3e1f0b9a" // stands in for anything private in a body
	// encoding/json copies a number's digits into its error, so an iid too big
	// for an int checks that decode errors stay out of the log.
	const digits = "70319991234567890123456"
	// The event name is request input too, so the log keeps at most 64 bytes of it.
	longEvent := "EVENT-" + strings.Repeat("e", 194)
	var logs logBuffer
	h := newHandler(t, &fakeQueue{}, logs.logger())
	full := newHandler(t, &fakeQueue{refuse: true}, logs.logger())

	note := load(t, "note-command.json", map[string]any{"object_attributes.note": "/police review\n" + marker})
	open := load(t, "mr-open.json", map[string]any{"object_attributes.title": marker, "object_attributes.description": marker})
	req := func(event, token string, body []byte) *http.Request {
		return newRequest(event, token, bytes.NewReader(body))
	}
	steps := []struct {
		name   string
		h      http.Handler
		r      *http.Request
		status int
	}{
		{"queued command", h, req(noteHook, secret, note), http.StatusAccepted},
		{"refused command", full, req(noteHook, secret, note), http.StatusOK},
		{"queued open", h, req(mrHook, secret, open), http.StatusAccepted},
		{"refused open", full, req(mrHook, secret, open), http.StatusOK},
		{"wrong token", h, req(noteHook, wrongToken, note), http.StatusUnauthorized},
		{"marker as the token", h, req(noteHook, marker, note), http.StatusUnauthorized},
		{"no token", h, req(noteHook, "", note), http.StatusUnauthorized},
		{"ignored note", h, req(noteHook, secret, load(t, "note-other.json", map[string]any{"object_attributes.note": marker})), http.StatusOK},
		{"edited command", h, req(noteHook, secret, load(t, "note-command.json", map[string]any{
			"object_attributes.note": "/police review\n" + marker, "object_attributes.action": "update"})), http.StatusOK},
		{"unknown event", h, req("Push Hook", secret, []byte(`{"object_kind":"push","ref":"`+marker+`"}`)), http.StatusOK},
		{"long event name", h, req(longEvent, secret, open), http.StatusOK},
		{"unknown merge request action", h, req(mrHook, secret, load(t, "mr-open.json", map[string]any{
			"object_attributes.action": marker})), http.StatusOK},
		{"unknown note action", h, req(noteHook, secret, load(t, "note-command.json", map[string]any{
			"object_attributes.action": marker})), http.StatusOK},
		{"queued confidential command", h, req(confidentialNoteHook, secret, note), http.StatusAccepted},
		{"not JSON", h, req(mrHook, secret, []byte(marker+" {")), http.StatusBadRequest},
		{"undecodable", h, req(noteHook, secret, []byte(`{"object_attributes":{"system":"`+marker+`"}}`)), http.StatusBadRequest},
		{"iid too big", h, req(mrHook, secret, load(t, "mr-open.json", map[string]any{
			"object_attributes.iid": json.Number(digits)})), http.StatusBadRequest},
		{"command with an iid too big", h, req(noteHook, secret, load(t, "note-command.json", map[string]any{
			"merge_request.iid": json.Number(digits)})), http.StatusBadRequest},
		{"no iid", h, req(mrHook, secret, load(t, "mr-open.json", map[string]any{
			"object_attributes.title": marker, "object_attributes.iid": removed{}})), http.StatusBadRequest},
		{"too big", h, req(noteHook, secret, load(t, "note-command.json", map[string]any{
			"object_attributes.note": "/police review\n" + marker + strings.Repeat("x", maxBody)})), http.StatusRequestEntityTooLarge},
	}
	private := []string{secret, wrongToken, marker, digits, longEvent[:65]}
	for _, s := range steps {
		rec := serve(s.h, s.r)
		if rec.Code != s.status {
			t.Errorf("%s: status = %d, want %d", s.name, rec.Code, s.status)
		}
		for _, p := range private {
			if strings.Contains(rec.Body.String(), p) {
				t.Errorf("%s: body %q contains %q", s.name, rec.Body.String(), p)
			}
		}
	}
	got := logs.String()
	// Without this, a handler that logged nothing at all would pass.
	if !strings.Contains(got, "level=WARN") {
		t.Fatalf("no warning in the log:\n%s", got)
	}
	for _, p := range private {
		if strings.Contains(got, p) {
			t.Errorf("the log contains %q:\n%s", p, got)
		}
	}
	// An action GitLab doesn't document is logged by a fixed name instead.
	if !strings.Contains(got, "action=other") {
		t.Errorf("no line logs action=other:\n%s", got)
	}
	// The cut keeps the first 64 bytes, enough to tell events apart.
	if !strings.Contains(got, longEvent[:64]) {
		t.Errorf("the log lacks the event name's first 64 bytes, %q:\n%s", longEvent[:64], got)
	}
}

// Each action GitLab documents is logged as it is, to show why an event was
// ignored.
func TestKnownActionsLogged(t *testing.T) {
	type logged struct {
		event  string
		body   []byte
		action string // as logged, quoted when empty
	}
	tests := []logged{
		{noteHook, load(t, "note-other.json", nil), "create"},
		{noteHook, load(t, "note-other.json", map[string]any{"object_attributes.action": removed{}}), `""`},
	}
	// Each on a closed merge request, so it is ignored, and the ignored line logs it.
	for _, a := range []string{"open", "reopen", "update", "close", "merge", "approved", "approval", "unapproved", "unapproval"} {
		body := load(t, "mr-open.json", map[string]any{"object_attributes.action": a, "object_attributes.state": "closed"})
		tests = append(tests, logged{mrHook, body, a})
	}
	for _, tt := range tests {
		t.Run(tt.event+"/"+tt.action, func(t *testing.T) {
			var logs logBuffer
			q := &fakeQueue{}
			check(t, deliver(newHandler(t, q, logs.logger()), tt.event, tt.body), q, http.StatusOK, nil)
			if !slices.Contains(strings.Fields(logs.String()), "action="+tt.action) {
				t.Errorf("no line logs action=%s:\n%s", tt.action, logs.String())
			}
		})
	}
}

func TestConcurrentDeliveries(t *testing.T) {
	const n = 32
	var logs logBuffer
	q := &fakeQueue{}
	h := newHandler(t, q, logs.logger())
	bodies := make([][]byte, n)
	for i := range n {
		bodies[i] = load(t, "mr-open.json", map[string]any{"object_attributes.iid": i + 1})
	}
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { codes[i] = deliver(h, mrHook, bodies[i]).Code })
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusAccepted {
			t.Errorf("delivery %d: status = %d, want %d", i+1, c, http.StatusAccepted)
		}
	}
	seen := map[int]bool{}
	for _, j := range q.jobs() {
		seen[j.Ref.IID] = true
	}
	if len(seen) != n {
		t.Errorf("queued %d distinct merge requests, want %d", len(seen), n)
	}
}
