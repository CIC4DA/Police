package review

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/CIC4DA/police/internal/diff"
	"github.com/CIC4DA/police/internal/llm"
	"github.com/CIC4DA/police/internal/llm/openai"
)

// The openai client must satisfy Model; this line stops compiling if it doesn't.
var _ Model = (*openai.Client)(nil)

// fakeModel answers each request with the next of its replies, and records the requests.
type fakeModel struct {
	replies []fakeReply
	reqs    []llm.Request
}

type fakeReply struct {
	text   string
	finish string
	err    error
}

func (m *fakeModel) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	m.reqs = append(m.reqs, req)
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	if len(m.reqs) > len(m.replies) {
		return llm.Response{}, errors.New("fake: no replies left")
	}
	r := m.replies[len(m.reqs)-1]
	return llm.Response{Text: r.text, FinishReason: r.finish}, r.err
}

// twoFiles adds lines 1–3 to a.go and 1–2 to b.go.
const twoFiles = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -0,0 +1,3 @@\n+package a\n+\n+var x = f()\n" +
	"diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -0,0 +1,2 @@\n+package b\n+// b\n"

func parseAll(t *testing.T, text string) []diff.FileDiff {
	t.Helper()
	files, err := diff.Parse(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// debugLog returns a logger that writes everything to buf.
func debugLog(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

const (
	noFindings = `{"findings": []}`
	onLine3    = `{"findings": [{"line": 3, "severity": "high", "title": "f's error is ignored", "confidence": 0.8}]}`
	notJSON    = `I found nothing wrong.`
)

// line3 is onLine3 as Review returns it, located on a.go's added line 3.
var line3 = Finding{File: "a.go", Line: 3, Severity: SeverityHigh, Title: "f's error is ignored", Confidence: 0.8,
	oldPath: "a.go", lineText: "var x = f()"}

func TestReview(t *testing.T) {
	files := parseAll(t, twoFiles)
	m := &fakeModel{replies: []fakeReply{
		{text: `{"findings": [{"line": 3, "severity": "high", "title": "f's error is ignored", "confidence": 0.8},
			{"line": 99, "severity": "low", "title": "far away", "confidence": 1}]}`},
		{text: noFindings},
	}}
	var logs bytes.Buffer
	r := &Reviewer{Model: m, Log: debugLog(&logs)}

	res, err := r.Review(context.Background(), files)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res, Result{Findings: []Finding{line3}}) {
		t.Errorf("result = %+v, want only the finding on line 3", res)
	}

	// One request per file, each the prompt buildPrompts makes, in JSON mode at
	// temperature 0, with the reply capped.
	if len(m.reqs) != 2 {
		t.Fatalf("%d requests, want 2", len(m.reqs))
	}
	for i, req := range m.reqs {
		prompts, _ := buildPrompts(files[i], DefaultContextTokens)
		if !reflect.DeepEqual(req.Messages, prompts[0].messages) || !req.JSON ||
			req.Temperature == nil || *req.Temperature != 0 || req.MaxTokens != maxReplyTokens {
			t.Errorf("request %d = %+v, want %s's prompt in JSON mode at temperature 0, replies capped at %d tokens",
				i, req, files[i].Path(), maxReplyTokens)
		}
	}
	for _, want := range []string{"msg=reviewing file=a.go files=1/2 part=1/1", "file=b.go files=2/2",
		`msg="finding dropped or moved" file=a.go note="line 99 is not`, `msg="reply read" file=a.go findings=1`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %q:\n%s", want, logs.String())
		}
	}
}

func TestReviewAsksAgain(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{{text: notJSON}, {text: onLine3}, {text: noFindings}}}
	var logs bytes.Buffer
	r := &Reviewer{Model: m, Log: debugLog(&logs)}

	res, err := r.Review(context.Background(), parseAll(t, twoFiles))
	if err != nil || !reflect.DeepEqual(res, Result{Findings: []Finding{line3}}) {
		t.Fatalf("got %+v, %v; want the finding from the second reply", res, err)
	}
	if len(m.reqs) != 3 || *m.reqs[1].Temperature != retryTemperature || !reflect.DeepEqual(m.reqs[1].Messages, m.reqs[0].Messages) {
		t.Errorf("requests = %+v, want a.go's prompt again at temperature %v", m.reqs, retryTemperature)
	}
	if *m.reqs[2].Temperature != 0 {
		t.Errorf("b.go's request has temperature %v, want 0 again", *m.reqs[2].Temperature)
	}
	// The whole reply can be long, so it goes out only at debug level.
	if !strings.Contains(logs.String(), `level=WARN msg="no findings object in the reply; asking again" file=a.go`) ||
		!strings.Contains(logs.String(), `level=DEBUG msg="unreadable reply" file=a.go reply="I found nothing wrong."`) {
		t.Errorf("logs lack the retry warning and the bad reply at debug level:\n%s", logs.String())
	}
}

func TestReviewSkipsAfterTwoBadReplies(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{{text: notJSON}, {text: notJSON}, {text: `{"findings": [{"line": 2, "severity": "low", "title": "t", "confidence": 1}]}`}}}
	r := &Reviewer{Model: m} // no Log: must not panic

	res, err := r.Review(context.Background(), parseAll(t, twoFiles))
	want := Result{
		Findings: []Finding{{File: "b.go", Line: 2, Severity: SeverityLow, Title: "t", Confidence: 1, oldPath: "b.go", lineText: "// b"}},
		Skipped:  []Skip{{Path: "a.go", Reason: "part 1 of 1: no findings object in the model's reply, even when asked again"}},
	}
	if err != nil || !reflect.DeepEqual(res, want) {
		t.Errorf("got %+v, %v\nwant %+v", res, err, want)
	}
}

// TestReviewModelError checks that a model error stops the review and comes
// back with the findings from the files before it.
func TestReviewModelError(t *testing.T) {
	boom := errors.New("connection refused")
	m := &fakeModel{replies: []fakeReply{{text: onLine3}, {err: boom}}}
	res, err := (&Reviewer{Model: m}).Review(context.Background(), parseAll(t, twoFiles))
	if !errors.Is(err, boom) || !strings.HasPrefix(err.Error(), "review: b.go: ") {
		t.Errorf("err = %v, want the model's error with the path", err)
	}
	if !reflect.DeepEqual(res, Result{Findings: []Finding{line3}}) {
		t.Errorf("result = %+v, want a.go's finding", res)
	}
}

func TestReviewCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m := &fakeModel{replies: []fakeReply{{text: noFindings}, {text: noFindings}}}
	if _, err := (&Reviewer{Model: m}).Review(ctx, parseAll(t, twoFiles)); !errors.Is(err, context.Canceled) || len(m.reqs) != 1 {
		t.Errorf("err = %v after %d requests, want context.Canceled after 1", err, len(m.reqs))
	}
}

func TestReviewCutShort(t *testing.T) {
	m := &fakeModel{replies: []fakeReply{{text: onLine3, finish: "length"}, {text: noFindings}}}
	var logs bytes.Buffer
	res, err := (&Reviewer{Model: m, Log: debugLog(&logs)}).Review(context.Background(), parseAll(t, twoFiles))
	if err != nil || len(res.Findings) != 1 || !strings.Contains(logs.String(), `level=WARN msg="reply cut short`) {
		t.Errorf("got %+v, %v; want the finding and a warning:\n%s", res, err, logs.String())
	}
}

func TestReviewLineTooLong(t *testing.T) {
	files := append(loadFixture(t, "long-line.diff"), parseAll(t, twoFiles)...)
	m := &fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}}

	res, err := (&Reviewer{Model: m}).Review(context.Background(), files)
	if err != nil || len(m.reqs) != 2 || !reflect.DeepEqual(res.Findings, []Finding{line3}) {
		t.Fatalf("got %+v, %v after %d requests; want the long file skipped and the others reviewed", res, err, len(m.reqs))
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Path != files[0].Path() ||
		!strings.HasPrefix(res.Skipped[0].Reason, "line too long to review: line ") {
		t.Errorf("skipped = %+v, want %s with the reason alone", res.Skipped, files[0].Path())
	}
}

func TestReviewContextTooSmall(t *testing.T) {
	m := &fakeModel{}
	_, err := (&Reviewer{Model: m, ContextTokens: 1000}).Review(context.Background(), parseAll(t, twoFiles))
	if err == nil || !strings.Contains(err.Error(), "no room") || len(m.reqs) != 0 {
		t.Errorf("err = %v after %d requests, want one about no room before any", err, len(m.reqs))
	}
}

// TestReviewChunks checks that a file too big for one prompt gets one request
// per chunk, sized to ContextTokens (0 meaning the default).
func TestReviewChunks(t *testing.T) {
	var big diff.FileDiff
	for _, f := range loadFixture(t, "xcrypto-v0.57.0-v0.58.0.diff") {
		if f.Path() == "acme/rfc8555_test.go" {
			big = f
		}
	}
	requests := map[int]int{}
	for _, window := range []int{0, 2500} {
		size := window
		if size == 0 {
			size = DefaultContextTokens
		}
		want, _ := buildPrompts(big, size)
		m := &fakeModel{}
		for range want {
			m.replies = append(m.replies, fakeReply{text: noFindings})
		}
		var logs bytes.Buffer
		_, err := (&Reviewer{Model: m, ContextTokens: window, Tests: true, Log: debugLog(&logs)}).Review(context.Background(), []diff.FileDiff{big})
		if err != nil || len(m.reqs) != len(want) {
			t.Fatalf("window %d: %d requests, %v; want %d", window, len(m.reqs), err, len(want))
		}
		for i, req := range m.reqs {
			if !reflect.DeepEqual(req.Messages, want[i].messages) {
				t.Errorf("window %d: request %d isn't chunk %d's prompt", window, i, i)
			}
		}
		if !strings.Contains(logs.String(), "part=2/") {
			t.Errorf("window %d: logs lack part 2:\n%s", window, logs.String())
		}
		requests[window] = len(m.reqs)
	}
	if requests[2500] <= requests[0] {
		t.Errorf("requests by window = %v, want more for the smaller window", requests)
	}
}
