package review

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/CIC4DA/police/internal/llm"
)

var (
	mrRef      = MRRef{Project: "group/sub/project", IID: 42}
	mrDiffRefs = DiffRefs{BaseSHA: strings.Repeat("b", 40), StartSHA: strings.Repeat("c", 40),
		HeadSHA: "0123456789abcdef0123456789abcdef01234567"}
)

const mrModel = "qwen2.5-coder:7b"

// ctxKey tags the caller's ctx, to show its values reach the platform even
// when posting has to run on a fresh ctx.
type ctxKey struct{}

// ctxSeen is what a platform call could tell about the ctx it was given.
type ctxSeen struct {
	live     bool      // ctx.Err() was nil
	deadline time.Time // zero when ctx had none
	value    any       // ctx.Value(ctxKey{})
}

func see(ctx context.Context) ctxSeen {
	d, _ := ctx.Deadline()
	return ctxSeen{live: ctx.Err() == nil, deadline: d, value: ctx.Value(ctxKey{})}
}

// fakePlatform serves one merge request from its fields and records every call.
type fakePlatform struct {
	mr      MergeRequest
	mrErr   error
	config  string // the .police.yml on the target branch; "" is an empty file, which means the defaults
	fileErr error
	diff    MRDiff
	diffErr error

	duringDiff func() // run inside Diff, as a newer push could arrive while it is fetched

	already        int    // comments PostComments finds already on the merge request; it posts the rest
	postErr        error  // returned with the count, as after a failure part-way through
	duringComments func() // run inside PostComments, after its ctx is recorded
	summaryErr     error

	calls       []string
	refs        []MRRef  // the ref each call got
	fileArgs    []string // "branch:path" for each File call
	diffRefs    []DiffRefs
	comments    []Comment // every comment PostComments got, over all its calls
	summaries   []string
	commentsCtx []ctxSeen
	summaryCtx  []ctxSeen
}

func (p *fakePlatform) MergeRequest(ctx context.Context, ref MRRef) (MergeRequest, error) {
	p.calls, p.refs = append(p.calls, "MergeRequest"), append(p.refs, ref)
	return p.mr, p.mrErr
}

func (p *fakePlatform) File(ctx context.Context, ref MRRef, branch, path string) ([]byte, error) {
	p.calls, p.refs = append(p.calls, "File"), append(p.refs, ref)
	p.fileArgs = append(p.fileArgs, branch+":"+path)
	if p.fileErr != nil {
		return nil, p.fileErr
	}
	return []byte(p.config), nil
}

func (p *fakePlatform) Diff(ctx context.Context, ref MRRef) (MRDiff, error) {
	p.calls, p.refs = append(p.calls, "Diff"), append(p.refs, ref)
	if p.duringDiff != nil {
		p.duringDiff()
	}
	return p.diff, p.diffErr
}

func (p *fakePlatform) PostComments(ctx context.Context, ref MRRef, refs DiffRefs, cs []Comment) (int, error) {
	p.calls, p.refs = append(p.calls, "PostComments"), append(p.refs, ref)
	p.diffRefs = append(p.diffRefs, refs)
	p.comments = append(p.comments, cs...)
	p.commentsCtx = append(p.commentsCtx, see(ctx))
	if p.duringComments != nil {
		p.duringComments()
	}
	return max(len(cs)-p.already, 0), p.postErr
}

func (p *fakePlatform) PostSummary(ctx context.Context, ref MRRef, body string) error {
	p.calls, p.refs = append(p.calls, "PostSummary"), append(p.refs, ref)
	p.summaries = append(p.summaries, body)
	p.summaryCtx = append(p.summaryCtx, see(ctx))
	return p.summaryErr
}

// newPlatform returns a platform serving a ready merge request into main with
// the diff text, and the files in skipped that it has no diff for.
func newPlatform(t *testing.T, diffText string, skipped ...Skip) *fakePlatform {
	t.Helper()
	return &fakePlatform{
		mr:   MergeRequest{Title: "Add things", WebURL: "https://gitlab.example/group/sub/project/-/merge_requests/42", TargetBranch: "main"},
		diff: MRDiff{Refs: mrDiffRefs, Files: parseAll(t, diffText), Skipped: skipped},
	}
}

func runMR(ctx context.Context, p *fakePlatform, m Model) (Result, error) {
	return (&MRReview{Reviewer: &Reviewer{Model: m}, Platform: p, ModelName: mrModel}).Run(ctx, mrRef)
}

// modelFinding is one finding as a model writes it, in the shape the prompt asks for.
func modelFinding(line int, severity, category, title string, confidence float64) string {
	return fmt.Sprintf(`{"line": %d, "severity": %q, "category": %q, "title": %q, "explanation": "Why it matters.", "confidence": %v}`,
		line, severity, category, title, confidence)
}

func reply(findings ...string) fakeReply {
	return fakeReply{text: `{"findings": [` + strings.Join(findings, ", ") + `]}`}
}

// sixLines adds lines 1–6 to c.go; sixFindings has one finding on each.
const sixLines = "diff --git a/c.go b/c.go\n--- a/c.go\n+++ b/c.go\n@@ -0,0 +1,6 @@\n" +
	"+package c\n+\n+func a() { f1() }\n+func b() { f2() }\n+func c() { f3() }\n+func d() { f4() }\n"

// Under the defaults (medium, 0.7) lines 1 and 2 fall below the thresholds,
// and the rest sort 4, 5, 6, 3.
var sixFindings = reply(
	modelFinding(1, "low", "bug", "low severity", 0.9),
	modelFinding(2, "high", "bug", "unsure", 0.5),
	modelFinding(3, "medium", "bug", "at both thresholds", 0.7),
	modelFinding(4, "high", "bug", "most serious", 0.95),
	modelFinding(5, "high", "bug", "serious", 0.8),
	modelFinding(6, "medium", "bug", "medium but sure", 0.9),
)

// defaultSummary is a summary with the default thresholds, which every test changes.
func defaultSummary(f func(*mrSummary)) mrSummary {
	s := mrSummary{MinSeverity: "medium", MinConfidence: 0.7, MaxComments: 10}
	f(&s)
	return s
}

// checkSummary checks that p got one summary note, and that it is the one s
// describes. summaryBody's wording has golden files of its own.
func checkSummary(t *testing.T, p *fakePlatform, s mrSummary) {
	t.Helper()
	s.HeadSHA, s.Model = mrDiffRefs.HeadSHA, mrModel
	if len(p.summaries) != 1 {
		t.Fatalf("%d summaries posted, want 1", len(p.summaries))
	}
	if want := summaryBody(s); p.summaries[0] != want {
		t.Errorf("summary =\n%s\nwant\n%s", p.summaries[0], want)
	}
}

func commentPlaces(cs []Comment) []string {
	out := []string{}
	for _, c := range cs {
		out = append(out, fmt.Sprintf("%s:%d", c.Path, c.Line))
	}
	return out
}

func findingPlaces(fs []Finding) []string {
	out := []string{}
	for _, f := range fs {
		out = append(out, fmt.Sprintf("%s:%d", f.File, f.Line))
	}
	return out
}

func TestMRRefString(t *testing.T) {
	for _, tt := range []struct {
		ref  MRRef
		want string
	}{
		{MRRef{Project: "group/sub/project", IID: 42}, "group/sub/project!42"},
		{MRRef{Project: "project", IID: 1}, "project!1"},
	} {
		if got := tt.ref.String(); got != tt.want {
			t.Errorf("%#v.String() = %q, want %q", tt.ref, got, tt.want)
		}
	}
}

// checkCallerCtx checks that each call in seen got the caller's ctx as it
// was: live, with no deadline added and with the caller's value.
func checkCallerCtx(t *testing.T, call string, seen []ctxSeen) {
	t.Helper()
	if len(seen) != 1 {
		t.Fatalf("%s called %d times, want once", call, len(seen))
	}
	if s := seen[0]; !s.live || !s.deadline.IsZero() || s.value != "tagged" {
		t.Errorf("%s got ctx live=%v deadline=%v value=%v, want the caller's: live, no deadline, value tagged",
			call, s.live, s.deadline, s.value)
	}
}

// wantPostTimeout is how long posting may take once the caller's ctx is
// done. A literal, so a change to postTimeout shows up here.
const wantPostTimeout = 30 * time.Second

// checkFreshCtx checks that each call in seen got a fresh ctx: live, with the
// caller's value, and a deadline wantPostTimeout after it was made, which was
// between start and end.
func checkFreshCtx(t *testing.T, call string, seen []ctxSeen, start, end time.Time) {
	t.Helper()
	if len(seen) != 1 {
		t.Fatalf("%s called %d times, want once", call, len(seen))
	}
	s := seen[0]
	if !s.live || s.value != "tagged" {
		t.Errorf("%s got ctx live=%v value=%v, want live, with the caller's values", call, s.live, s.value)
	}
	if s.deadline.Before(start.Add(wantPostTimeout)) || s.deadline.After(end.Add(wantPostTimeout)) {
		t.Errorf("%s got deadline %v, want %v after a moment between %v and %v",
			call, s.deadline, wantPostTimeout, start, end)
	}
}

// taggedCtx returns a cancellable ctx carrying a value, so the platform can
// tell the caller's ctx, or one made from it, from any other.
func taggedCtx() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "tagged"))
}

// TestMRReviewFlow checks the calls a review makes, and what each one gets.
func TestMRReviewFlow(t *testing.T) {
	p := newPlatform(t, twoFiles)
	p.mr.TargetBranch = "release/1.x"
	m := &fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}}
	ctx, cancel := taggedCtx()
	defer cancel()

	res, err := runMR(ctx, p, m)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"MergeRequest", "File", "Diff", "PostComments", "PostSummary"}; !slices.Equal(p.calls, want) {
		t.Errorf("calls = %v, want %v", p.calls, want)
	}
	for i, r := range p.refs {
		if r != mrRef {
			t.Errorf("%s got ref %v, want %v", p.calls[i], r, mrRef)
		}
	}
	// The settings come from the branch the merge request goes into, not its own.
	if want := []string{"release/1.x:.police.yml"}; !slices.Equal(p.fileArgs, want) {
		t.Errorf("File got %v, want %v", p.fileArgs, want)
	}
	if len(p.diffRefs) != 1 || p.diffRefs[0] != mrDiffRefs {
		t.Errorf("PostComments got refs %+v, want the diff's %+v", p.diffRefs, mrDiffRefs)
	}
	if len(m.reqs) != 2 {
		t.Errorf("%d model requests, want one per file", len(m.reqs))
	}
	if len(res.Findings) != 1 || res.Skipped == nil || len(res.Skipped) != 0 {
		t.Errorf("result = %#v, want a.go's finding and an empty, non-nil skip list", res)
	}
	// A live ctx is used as it is: no fresh ctx, and no deadline of Police's own.
	checkCallerCtx(t, "PostComments", p.commentsCtx)
	checkCallerCtx(t, "PostSummary", p.summaryCtx)
	checkSummary(t, p, defaultSummary(func(s *mrSummary) { s.Changed, s.Posted = 2, 1 }))
}

// TestMRReviewNoComments checks that with nothing to comment on, PostComments
// isn't called, and the summary still is.
func TestMRReviewNoComments(t *testing.T) {
	tests := []struct {
		name   string
		diff   string
		config string
		reply  []fakeReply
		s      mrSummary
	}{
		{name: "no findings", diff: twoFiles, reply: []fakeReply{{text: noFindings}, {text: noFindings}},
			s: defaultSummary(func(s *mrSummary) { s.Changed = 2 })},
		{name: "max_comments 0", diff: sixLines, config: "review:\n  max_comments: 0\n", reply: []fakeReply{sixFindings},
			s: defaultSummary(func(s *mrSummary) { s.Changed, s.MaxComments, s.BelowThreshold, s.OverCap = 1, 0, 2, 4 })},
		{name: "all below the thresholds", diff: sixLines, config: "review:\n  min_confidence: 0.99\n", reply: []fakeReply{sixFindings},
			s: defaultSummary(func(s *mrSummary) { s.Changed, s.MinConfidence, s.BelowThreshold = 1, 0.99, 6 })},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlatform(t, tt.diff)
			p.config = tt.config
			res, err := runMR(context.Background(), p, &fakeModel{replies: tt.reply})
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"MergeRequest", "File", "Diff", "PostSummary"}; !slices.Equal(p.calls, want) {
				t.Errorf("calls = %v, want %v", p.calls, want)
			}
			// Non-nil, so the JSON output says [] rather than null.
			if res.Findings == nil || res.Skipped == nil || len(res.Findings)+len(res.Skipped) != 0 {
				t.Errorf("result = %#v, want empty, non-nil lists", res)
			}
			checkSummary(t, p, tt.s)
			if strings.Contains(p.summaries[0], "could not be posted") {
				t.Errorf("summary reports a failed post:\n%s", p.summaries[0])
			}
		})
	}
}

// TestMRReviewNotReviewed checks the settings that turn a review off: nothing
// is fetched past the settings, nothing is posted, and it isn't an error.
func TestMRReviewNotReviewed(t *testing.T) {
	tests := []struct {
		name    string
		draft   bool
		config  string
		fileErr error
	}{
		{name: "draft, empty .police.yml", draft: true},
		{name: "draft, no .police.yml", draft: true, fileErr: ErrNotFound},
		{name: "draft, skip_drafts true", draft: true, config: "review:\n  skip_drafts: true\n"},
		{name: "disabled", config: "enabled: false\n"},
		{name: "disabled draft that skip_drafts allows", draft: true, config: "enabled: false\nreview:\n  skip_drafts: false\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlatform(t, twoFiles)
			p.mr.Draft, p.config, p.fileErr = tt.draft, tt.config, tt.fileErr
			m := &fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}}

			res, err := runMR(context.Background(), p, m)
			if err != nil {
				t.Errorf("err = %v, want nil", err)
			}
			if len(res.Findings)+len(res.Skipped) != 0 {
				t.Errorf("result = %+v, want empty", res)
			}
			if want := []string{"MergeRequest", "File"}; !slices.Equal(p.calls, want) || len(m.reqs) != 0 {
				t.Errorf("calls = %v and %d model requests, want %v and none", p.calls, len(m.reqs), want)
			}
		})
	}
}

func TestMRReviewDraftAllowed(t *testing.T) {
	p := newPlatform(t, twoFiles)
	p.mr.Draft, p.config = true, "review:\n  skip_drafts: false\n"
	m := &fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}}

	res, err := runMR(context.Background(), p, m)
	if err != nil || len(m.reqs) != 2 {
		t.Fatalf("err = %v after %d model requests, want the draft reviewed", err, len(m.reqs))
	}
	if got := commentPlaces(p.comments); !slices.Equal(got, []string{"a.go:3"}) || len(res.Findings) != 1 {
		t.Errorf("comments on %v, result %+v; want a.go:3 posted", got, res)
	}
	checkSummary(t, p, defaultSummary(func(s *mrSummary) { s.Changed, s.Posted = 2, 1 }))
}

// TestMRReviewDrafts checks that MRReview.Drafts reviews a draft that
// skip_drafts would skip, and overrides nothing else: enabled: false still wins.
func TestMRReviewDrafts(t *testing.T) {
	tests := []struct {
		name     string
		draft    bool // the merge request is a draft
		drafts   bool // MRReview.Drafts
		config   string
		fileErr  error
		reviewed bool
	}{
		{name: "draft, empty .police.yml", draft: true},
		{name: "draft, empty .police.yml, Drafts", draft: true, drafts: true, reviewed: true},
		{name: "draft, no .police.yml, Drafts", draft: true, drafts: true, fileErr: ErrNotFound, reviewed: true},
		{name: "draft, skip_drafts true", draft: true, config: "review:\n  skip_drafts: true\n"},
		{name: "draft, skip_drafts true, Drafts", draft: true, drafts: true, config: "review:\n  skip_drafts: true\n", reviewed: true},
		{name: "draft, disabled, Drafts", draft: true, drafts: true, config: "enabled: false\n"},
		{name: "ready, disabled, Drafts", drafts: true, config: "enabled: false\n"},
		{name: "ready, Drafts", drafts: true, reviewed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlatform(t, twoFiles)
			p.mr.Draft, p.config, p.fileErr = tt.draft, tt.config, tt.fileErr
			m := &fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}}

			res, err := (&MRReview{Reviewer: &Reviewer{Model: m}, Platform: p, ModelName: mrModel, Drafts: tt.drafts}).Run(context.Background(), mrRef)
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if !tt.reviewed {
				if want := []string{"MergeRequest", "File"}; !slices.Equal(p.calls, want) || len(m.reqs) != 0 || len(res.Findings) != 0 {
					t.Errorf("calls = %v, %d model requests, result %+v; want %v and nothing reviewed", p.calls, len(m.reqs), res, want)
				}
				return
			}
			if want := []string{"MergeRequest", "File", "Diff", "PostComments", "PostSummary"}; !slices.Equal(p.calls, want) || len(m.reqs) != 2 {
				t.Errorf("calls = %v after %d model requests, want %v after 2", p.calls, len(m.reqs), want)
			}
			if got := commentPlaces(p.comments); !slices.Equal(got, []string{"a.go:3"}) || len(res.Findings) != 1 {
				t.Errorf("comments on %v, result %+v; want a.go:3 posted", got, res)
			}
			checkSummary(t, p, defaultSummary(func(s *mrSummary) { s.Changed, s.Posted = 2, 1 }))
		})
	}
}

// ignoreDiff has three files the reviewer reviews (a.go, b.go, and src/b.go,
// renamed out of vendor/), four that .police.yml ignores (vendor/x.go,
// gen/y.go, the new gen/z.go, and vendor/a.go, renamed into vendor/) and two
// the reviewer skips itself (go.sum, b_test.go).
const ignoreDiff = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -0,0 +1,2 @@\n+package a\n+var A = 1\n" +
	"diff --git a/vendor/x.go b/vendor/x.go\n--- a/vendor/x.go\n+++ b/vendor/x.go\n@@ -0,0 +1,2 @@\n+package x\n+var X = 1\n" +
	"diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -0,0 +1 @@\n+example.com/m v1.0.0 h1:abc=\n" +
	"diff --git a/gen/y.go b/gen/y.go\n--- a/gen/y.go\n+++ b/gen/y.go\n@@ -0,0 +1,2 @@\n+package y\n+var Y = 1\n" +
	"diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -0,0 +1,2 @@\n+package b\n+var B = 1\n" +
	"diff --git a/b_test.go b/b_test.go\n--- a/b_test.go\n+++ b/b_test.go\n@@ -0,0 +1 @@\n+package b\n" +
	"diff --git a/gen/z.go b/gen/z.go\nnew file mode 100644\n--- /dev/null\n+++ b/gen/z.go\n@@ -0,0 +1,2 @@\n+package z\n+var Z = 1\n" +
	"diff --git a/src/a.go b/vendor/a.go\nsimilarity index 90%\nrename from src/a.go\nrename to vendor/a.go\n" +
	"--- a/src/a.go\n+++ b/vendor/a.go\n@@ -1,2 +1,2 @@\n package a\n-var MovedIn = 1\n+var MovedIn = 2\n" +
	"diff --git a/vendor/b.go b/src/b.go\nsimilarity index 90%\nrename from vendor/b.go\nrename to src/b.go\n" +
	"--- a/vendor/b.go\n+++ b/src/b.go\n@@ -1,2 +1,2 @@\n package b\n-var MovedOut = 1\n+var MovedOut = 2\n"

// TestMRReviewIgnore checks that .police.yml's ignore list is matched against
// each file's new path: a new file has no old one, and a rename counts where it goes.
func TestMRReviewIgnore(t *testing.T) {
	tooBig := Skip{Path: "huge.go", Reason: "too large for the platform to show"}
	p := newPlatform(t, ignoreDiff, tooBig)
	p.config = "ignore:\n  - \"vendor/**\"\n  - \"gen/**\"\n"
	m := &fakeModel{replies: []fakeReply{{text: noFindings}, {text: noFindings}, {text: noFindings}}}

	res, err := runMR(context.Background(), p, m)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.reqs) != 3 {
		t.Fatalf("%d model requests, want 3: a.go, b.go and src/b.go", len(m.reqs))
	}
	if !strings.Contains(m.reqs[2].Messages[1].Content, "File: src/b.go (renamed from vendor/b.go)") {
		t.Errorf("third request isn't src/b.go's:\n%s", m.reqs[2].Messages[1].Content)
	}
	for i, req := range m.reqs {
		for _, msg := range req.Messages {
			for _, ignored := range []string{"vendor/x.go", "package x", "gen/y.go", "package y",
				"gen/z.go", "package z", "vendor/a.go", "MovedIn"} {
				if strings.Contains(msg.Content, ignored) {
					t.Errorf("request %d holds %q, which .police.yml ignores", i, ignored)
				}
			}
		}
	}
	// vendor/x.go would be "vendored code" to the reviewer: .police.yml comes first.
	want := []Skip{
		tooBig,
		{Path: "vendor/x.go", Reason: "ignored by .police.yml"},
		{Path: "gen/y.go", Reason: "ignored by .police.yml"},
		{Path: "gen/z.go", Reason: "ignored by .police.yml"},
		{Path: "vendor/a.go", Reason: "ignored by .police.yml"},
		{Path: "go.sum", Reason: "lock file"},
		{Path: "b_test.go", Reason: "test file"},
	}
	if !slices.Equal(res.Skipped, want) {
		t.Errorf("skipped =\n%+v\nwant\n%+v", res.Skipped, want)
	}
	checkSummary(t, p, defaultSummary(func(s *mrSummary) { s.Changed, s.Skipped = 10, want }))
}

func TestMRReviewThresholds(t *testing.T) {
	tests := []struct {
		name   string
		config string
		want   []string  // the comments posted, in order
		s      mrSummary // the summary's counts and thresholds
	}{
		{
			name: "defaults",
			want: []string{"c.go:4", "c.go:5", "c.go:6", "c.go:3"},
			s:    mrSummary{MinSeverity: "medium", MinConfidence: 0.7, MaxComments: 10, Posted: 4, BelowThreshold: 2},
		},
		{
			name:   "max_comments 2 keeps the most serious, then the most confident",
			config: "review:\n  max_comments: 2\n",
			want:   []string{"c.go:4", "c.go:5"},
			s:      mrSummary{MinSeverity: "medium", MinConfidence: 0.7, MaxComments: 2, Posted: 2, BelowThreshold: 2, OverCap: 2},
		},
		{
			name:   "max_comments one short",
			config: "review:\n  max_comments: 3\n",
			want:   []string{"c.go:4", "c.go:5", "c.go:6"},
			s:      mrSummary{MinSeverity: "medium", MinConfidence: 0.7, MaxComments: 3, Posted: 3, BelowThreshold: 2, OverCap: 1},
		},
		{
			name:   "max_comments exactly enough",
			config: "review:\n  max_comments: 4\n",
			want:   []string{"c.go:4", "c.go:5", "c.go:6", "c.go:3"},
			s:      mrSummary{MinSeverity: "medium", MinConfidence: 0.7, MaxComments: 4, Posted: 4, BelowThreshold: 2},
		},
		{
			name:   "max_comments 0 posts only the summary",
			config: "review:\n  max_comments: 0\n",
			want:   []string{},
			s:      mrSummary{MinSeverity: "medium", MinConfidence: 0.7, MaxComments: 0, BelowThreshold: 2, OverCap: 4},
		},
		{
			name:   "high and 0.9",
			config: "review:\n  min_severity: high\n  min_confidence: 0.9\n",
			want:   []string{"c.go:4"},
			s:      mrSummary{MinSeverity: "high", MinConfidence: 0.9, MaxComments: 10, Posted: 1, BelowThreshold: 5},
		},
		{
			// Severity outranks confidence: high at 0.5 comes before medium at 0.9.
			name:   "low and 0 keep everything",
			config: "review:\n  min_severity: low\n  min_confidence: 0\n",
			want:   []string{"c.go:4", "c.go:5", "c.go:2", "c.go:6", "c.go:3", "c.go:1"},
			s:      mrSummary{MinSeverity: "low", MinConfidence: 0, MaxComments: 10, Posted: 6},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlatform(t, sixLines)
			p.config = tt.config
			res, err := runMR(context.Background(), p, &fakeModel{replies: []fakeReply{sixFindings}})
			if err != nil {
				t.Fatal(err)
			}
			if got := commentPlaces(p.comments); !slices.Equal(got, tt.want) {
				t.Errorf("comments on %v, want %v", got, tt.want)
			}
			if got := findingPlaces(res.Findings); !slices.Equal(got, tt.want) {
				t.Errorf("result findings on %v, want %v", got, tt.want)
			}
			tt.s.Changed = 1
			checkSummary(t, p, tt.s)
		})
	}
}

// TestMRReviewOrder checks the order among findings of one severity: the most
// confident first, then by file and line.
func TestMRReviewOrder(t *testing.T) {
	p := newPlatform(t, twoFiles)
	m := &fakeModel{replies: []fakeReply{
		reply(modelFinding(3, "high", "bug", "three", 0.9), modelFinding(1, "high", "bug", "one", 0.9)),
		reply(modelFinding(2, "high", "bug", "two", 0.9), modelFinding(1, "high", "bug", "sure", 0.95)),
	}}
	if _, err := runMR(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	if got, want := commentPlaces(p.comments), []string{"b.go:1", "a.go:1", "a.go:3", "b.go:2"}; !slices.Equal(got, want) {
		t.Errorf("comments on %v, want %v", got, want)
	}
}

func TestMRReviewAlreadyPosted(t *testing.T) {
	p := newPlatform(t, sixLines)
	p.already = 1
	if _, err := runMR(context.Background(), p, &fakeModel{replies: []fakeReply{sixFindings}}); err != nil {
		t.Fatal(err)
	}
	checkSummary(t, p, defaultSummary(func(s *mrSummary) {
		s.Changed, s.Posted, s.AlreadyPosted, s.BelowThreshold = 1, 3, 1, 2
	}))
	if !strings.Contains(p.summaries[0], "3 new comments, 1 already on this merge request") {
		t.Errorf("summary lacks the counts:\n%s", p.summaries[0])
	}
}

// positionsDiff edits m.go, adds n.go and renames old/r.go to new/r.go.
const positionsDiff = "diff --git a/m.go b/m.go\n--- a/m.go\n+++ b/m.go\n@@ -10,3 +10,4 @@ func m() int {\n" +
	" \tx := 1\n+\ty := 2\n \treturn x\n }\n" +
	"diff --git a/n.go b/n.go\nnew file mode 100644\n--- /dev/null\n+++ b/n.go\n@@ -0,0 +1,2 @@\n" +
	"+package n\n+var v = load()\n" +
	"diff --git a/old/r.go b/new/r.go\nsimilarity index 80%\nrename from old/r.go\nrename to new/r.go\n" +
	"--- a/old/r.go\n+++ b/new/r.go\n@@ -1,3 +1,3 @@\n package r\n-var a = 1\n+var a = 2\n var b = 3\n"

func TestMRReviewPositions(t *testing.T) {
	p := newPlatform(t, positionsDiff)
	m := &fakeModel{replies: []fakeReply{
		reply(modelFinding(11, "high", "bug", "y is unused", 0.9), modelFinding(12, "high", "bug", "x is returned", 0.8)),
		reply(modelFinding(2, "high", "error-handling", "load's error is lost", 0.9)),
		reply(modelFinding(2, "high", "bug", "a changed", 0.9), modelFinding(3, "medium", "bug", "b is unused", 0.8)),
	}}
	res, err := runMR(context.Background(), p, m)
	if err != nil {
		t.Fatal(err)
	}

	type place struct {
		oldPath  string
		oldLine  int
		lineText string // the cited diff line, which the fingerprint hashes
	}
	want := map[string]place{
		"m.go:11":    {"m.go", 0, "\ty := 2"},      // added
		"m.go:12":    {"m.go", 11, "\treturn x"},   // context: old line 11
		"n.go:2":     {"", 0, "var v = load()"},    // a new file has no old path
		"new/r.go:2": {"old/r.go", 0, "var a = 2"}, // added in a renamed file
		"new/r.go:3": {"old/r.go", 3, "var b = 3"}, // context in a renamed file
	}
	if len(p.comments) != len(want) || len(res.Findings) != len(want) {
		t.Fatalf("%d comments and %d findings, want %d of each", len(p.comments), len(res.Findings), len(want))
	}
	for i, c := range p.comments {
		key := fmt.Sprintf("%s:%d", c.Path, c.Line)
		w, ok := want[key]
		if !ok {
			t.Errorf("comment on %s, which no finding cites", key)
			continue
		}
		if c.OldPath != w.oldPath || c.OldLine != w.oldLine {
			t.Errorf("%s: old position %q:%d, want %q:%d", key, c.OldPath, c.OldLine, w.oldPath, w.oldLine)
		}
		// Comments come in the result's order, so each matches its finding.
		f := res.Findings[i]
		if f.File != c.Path || f.Line != c.Line {
			t.Fatalf("comment %d is on %s, finding %d on %s:%d", i, key, i, f.File, f.Line)
		}
		if !fingerprintPattern.MatchString(c.Fingerprint) || c.Fingerprint != f.fingerprint() {
			t.Errorf("%s: fingerprint %q, want the finding's %q", key, c.Fingerprint, f.fingerprint())
		}
		byHand := Finding{File: c.Path, Category: f.Category, lineText: w.lineText}
		if c.Fingerprint != byHand.fingerprint() {
			t.Errorf("%s: fingerprint %q isn't that of %q", key, c.Fingerprint, w.lineText)
		}
		if c.Body != commentBody(f) {
			t.Errorf("%s: body =\n%s\nwant\n%s", key, c.Body, commentBody(f))
		}
	}
}

// sameText has "return err" on lines 5 and 8, so findings of one category on
// those lines share a fingerprint.
const sameText = "diff --git a/e.go b/e.go\n--- a/e.go\n+++ b/e.go\n@@ -0,0 +1,9 @@\n" +
	"+package e\n+\n+func f() error {\n+\tif err := g(); err != nil {\n+\t\treturn err\n+\t}\n" +
	"+\tif err := h(); err != nil {\n+\t\treturn err\n+\t}\n"

func TestMRReviewSameFingerprint(t *testing.T) {
	p := newPlatform(t, sameText)
	m := &fakeModel{replies: []fakeReply{reply(
		modelFinding(5, "medium", "error-handling", "error returned without context", 0.8),
		modelFinding(8, "medium", "error-handling", "error returned without context", 0.8),
	)}}
	if _, err := runMR(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	if got := commentPlaces(p.comments); !slices.Equal(got, []string{"e.go:5", "e.go:8"}) {
		t.Fatalf("comments on %v, want e.go:5 and e.go:8", got)
	}
	if p.comments[0].Fingerprint != p.comments[1].Fingerprint {
		t.Errorf("fingerprints %q and %q differ, want them equal", p.comments[0].Fingerprint, p.comments[1].Fingerprint)
	}
}

// cancelOnRequest cancels the review's ctx when the model gets its nth
// request, as a CI timeout or SIGTERM would part-way through a review.
type cancelOnRequest struct {
	*fakeModel
	n      int
	cancel context.CancelFunc
}

func (m cancelOnRequest) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if len(m.reqs)+1 == m.n {
		m.cancel()
	}
	return m.fakeModel.Complete(ctx, req)
}

// TestMRReviewPartial checks that a review that stops part-way still posts
// what it found, on a live ctx, and says it stopped early.
func TestMRReviewPartial(t *testing.T) {
	boom := errors.New("connection refused")
	tests := []struct {
		name    string
		model   func(cancel context.CancelFunc) Model
		wantErr error
		fresh   bool // posting must run on a fresh ctx, with its own deadline
	}{
		{
			// The ctx is still live, so a fresh one would only drop the caller's deadline.
			name: "model fails on the second file",
			model: func(context.CancelFunc) Model {
				return &fakeModel{replies: []fakeReply{{text: onLine3}, {err: boom}}}
			},
			wantErr: boom,
		},
		{
			name: "ctx cancelled during the review",
			model: func(cancel context.CancelFunc) Model {
				return cancelOnRequest{&fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}}, 2, cancel}
			},
			wantErr: context.Canceled,
			fresh:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := taggedCtx()
			defer cancel()
			p := newPlatform(t, twoFiles)

			start := time.Now()
			res, err := runMR(ctx, p, tt.model(cancel))
			end := time.Now()
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
			if got := commentPlaces(p.comments); !slices.Equal(got, []string{"a.go:3"}) || len(res.Findings) != 1 {
				t.Errorf("comments on %v, result %+v; want a.go's finding posted", got, res)
			}
			checkSummary(t, p, defaultSummary(func(s *mrSummary) { s.Changed, s.Posted, s.StoppedEarly = 2, 1, true }))
			if !strings.Contains(p.summaries[0], "Stopped early") {
				t.Errorf("summary doesn't say the review stopped early:\n%s", p.summaries[0])
			}

			if tt.fresh {
				checkFreshCtx(t, "PostComments", p.commentsCtx, start, end)
				checkFreshCtx(t, "PostSummary", p.summaryCtx, start, end)
			} else {
				checkCallerCtx(t, "PostComments", p.commentsCtx)
				checkCallerCtx(t, "PostSummary", p.summaryCtx)
			}
		})
	}
}

// TestMRReviewCancelledWhilePosting checks that the summary is still posted
// when the caller's ctx ends during PostComments, as a CI timeout can.
func TestMRReviewCancelledWhilePosting(t *testing.T) {
	ctx, cancel := taggedCtx()
	defer cancel()
	p := newPlatform(t, twoFiles)
	p.duringComments, p.postErr = cancel, context.Canceled

	start := time.Now()
	res, err := runMR(ctx, p, &fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}})
	end := time.Now()
	if !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "review: posting comments: ") {
		t.Errorf("err = %v, want the cancelled post", err)
	}
	if len(res.Findings) != 1 {
		t.Errorf("result = %+v, want a.go's finding", res)
	}
	checkCallerCtx(t, "PostComments", p.commentsCtx)
	checkFreshCtx(t, "PostSummary", p.summaryCtx, start, end)
	checkSummary(t, p, defaultSummary(func(s *mrSummary) { s.Changed, s.Posted, s.PostFailed = 2, 1, true }))
}

// cancelAfterRequest cancels the review's ctx once the model has answered its
// nth request, so the review itself finishes.
type cancelAfterRequest struct {
	*fakeModel
	n      int
	cancel func()
}

func (m cancelAfterRequest) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	resp, err := m.fakeModel.Complete(ctx, req)
	if len(m.reqs) == m.n {
		m.cancel()
	}
	return resp, err
}

// cancelAt arranges for cancel to be called at one point of a review of
// twoFiles, and returns the model to review with.
type cancelAt func(p *fakePlatform, m *fakeModel, cancel func()) Model

var (
	beforeRun cancelAt = func(_ *fakePlatform, m *fakeModel, cancel func()) Model {
		cancel()
		return m
	}
	whileFetchingDiff cancelAt = func(p *fakePlatform, m *fakeModel, cancel func()) Model {
		p.duringDiff = cancel
		return m
	}
	// A real platform's fetch fails once its ctx is cancelled.
	whileFetchingDiffFails cancelAt = func(p *fakePlatform, m *fakeModel, cancel func()) Model {
		p.duringDiff, p.diffErr = cancel, context.Canceled
		return m
	}
	duringReview cancelAt = func(_ *fakePlatform, m *fakeModel, cancel func()) Model {
		return cancelOnRequest{m, 2, cancel}
	}
	afterLastReply cancelAt = func(_ *fakePlatform, m *fakeModel, cancel func()) Model {
		return cancelAfterRequest{m, 2, cancel}
	}
	whilePosting cancelAt = func(p *fakePlatform, m *fakeModel, cancel func()) Model {
		p.duringComments = cancel
		return m
	}
	whilePostingFails cancelAt = func(p *fakePlatform, m *fakeModel, cancel func()) Model {
		p.duringComments, p.postErr = cancel, context.Canceled
		return m
	}
)

// TestMRReviewSuperseded checks that once the review's ctx is cancelled with
// ErrSuperseded, at any of the points Run checks it, nothing more is posted
// and the error says why.
func TestMRReviewSuperseded(t *testing.T) {
	fetched := []string{"MergeRequest", "File", "Diff"}
	tests := []struct {
		name      string
		cause     error       // nil means ErrSuperseded itself
		replies   []fakeReply // nil means a finding on a.go:3, then none on b.go
		at        cancelAt
		wantCalls []string // nil: any prefix of fetched
		wantReqs  int
	}{
		{name: "before the run", at: beforeRun},
		{name: "while fetching the diff", at: whileFetchingDiff, wantCalls: fetched},
		{name: "while fetching the diff, which fails", at: whileFetchingDiffFails, wantCalls: fetched},
		{name: "during the review", at: duringReview, wantCalls: fetched, wantReqs: 2},
		{name: "after the last reply", at: afterLastReply, wantCalls: fetched, wantReqs: 2},
		{name: "after the last reply, with nothing to comment on", at: afterLastReply,
			replies: []fakeReply{{text: noFindings}, {text: noFindings}}, wantCalls: fetched, wantReqs: 2},
		{name: "while posting comments", at: whilePosting,
			wantCalls: []string{"MergeRequest", "File", "Diff", "PostComments"}, wantReqs: 2},
		{name: "while posting comments, which fail", at: whilePostingFails,
			wantCalls: []string{"MergeRequest", "File", "Diff", "PostComments"}, wantReqs: 2},
		{name: "wrapped cause, during the review", at: duringReview,
			cause: fmt.Errorf("push %s: %w", strings.Repeat("d", 40), ErrSuperseded), wantCalls: fetched, wantReqs: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancelCause := context.WithCancelCause(context.WithValue(context.Background(), ctxKey{}, "tagged"))
			defer cancelCause(nil)
			cause := cmp.Or(tt.cause, ErrSuperseded)
			replies := tt.replies
			if replies == nil {
				replies = []fakeReply{{text: onLine3}, {text: noFindings}}
			}
			p := newPlatform(t, twoFiles)
			fm := &fakeModel{replies: replies}

			res, err := runMR(ctx, p, tt.at(p, fm, func() { cancelCause(cause) }))
			if !errors.Is(err, ErrSuperseded) {
				t.Errorf("err = %v, want it to match ErrSuperseded", err)
			}
			// Non-nil, so the JSON output says [] rather than null.
			if res.Findings == nil || res.Skipped == nil || len(res.Findings)+len(res.Skipped) != 0 {
				t.Errorf("result = %#v, want empty, non-nil lists", res)
			}
			if len(p.summaries) != 0 {
				t.Errorf("%d summaries posted, want none:\n%s", len(p.summaries), p.summaries[0])
			}
			if tt.wantCalls == nil {
				if len(p.calls) > len(fetched) || !slices.Equal(p.calls, fetched[:len(p.calls)]) {
					t.Errorf("calls = %v, want no more than %v", p.calls, fetched)
				}
			} else if !slices.Equal(p.calls, tt.wantCalls) {
				t.Errorf("calls = %v, want %v", p.calls, tt.wantCalls)
			}
			if len(fm.reqs) != tt.wantReqs {
				t.Errorf("%d model requests, want %d", len(fm.reqs), tt.wantReqs)
			}
		})
	}
}

// TestMRReviewOtherCancel checks that a ctx cancelled any way but with
// ErrSuperseded, as by a shutdown, still posts the findings so far and a
// summary, on a fresh ctx, at each point where Run looks for ErrSuperseded.
func TestMRReviewOtherCancel(t *testing.T) {
	causes := []struct {
		name  string
		cause error // nil: a plain cancel
	}{
		{name: "plain cancel"},
		{name: "shutdown", cause: errors.New("queue: shutting down")},
	}
	points := []struct {
		name          string
		at            cancelAt
		wantErr       error // nil: no error
		comments      []string
		freshComments bool // PostComments runs on a fresh ctx, not the caller's
		s             func(*mrSummary)
	}{
		{name: "while fetching the diff", at: whileFetchingDiff, wantErr: context.Canceled, comments: []string{},
			s: func(s *mrSummary) { s.Changed, s.StoppedEarly = 2, true }},
		{name: "during the review", at: duringReview, wantErr: context.Canceled, comments: []string{"a.go:3"}, freshComments: true,
			s: func(s *mrSummary) { s.Changed, s.Posted, s.StoppedEarly = 2, 1, true }},
		// The review finished, so nothing was lost and it isn't an error.
		{name: "after the last reply", at: afterLastReply, comments: []string{"a.go:3"}, freshComments: true,
			s: func(s *mrSummary) { s.Changed, s.Posted = 2, 1 }},
		{name: "while posting comments", at: whilePostingFails, wantErr: context.Canceled, comments: []string{"a.go:3"},
			s: func(s *mrSummary) { s.Changed, s.Posted, s.PostFailed = 2, 1, true }},
	}
	for _, c := range causes {
		for _, pt := range points {
			t.Run(c.name+"/"+pt.name, func(t *testing.T) {
				ctx, cancelCause := context.WithCancelCause(context.WithValue(context.Background(), ctxKey{}, "tagged"))
				defer cancelCause(nil)
				p := newPlatform(t, twoFiles)
				m := pt.at(p, &fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}}, func() { cancelCause(c.cause) })

				start := time.Now()
				_, err := runMR(ctx, p, m)
				end := time.Now()
				if !errors.Is(err, pt.wantErr) || errors.Is(err, ErrSuperseded) {
					t.Errorf("err = %v, want %v and not ErrSuperseded", err, pt.wantErr)
				}
				if got := commentPlaces(p.comments); !slices.Equal(got, pt.comments) {
					t.Errorf("comments on %v, want %v", got, pt.comments)
				}
				checkSummary(t, p, defaultSummary(pt.s))
				checkFreshCtx(t, "PostSummary", p.summaryCtx, start, end)
				if pt.freshComments {
					checkFreshCtx(t, "PostComments", p.commentsCtx, start, end)
				}
			})
		}
	}
}

// TestPostContext checks the ctx each post runs on: the caller's while it is
// live, a fresh one with a deadline of its own once it ended any other way,
// and the superseded ctx itself, so no post goes out for an old head.
func TestPostContext(t *testing.T) {
	tagged := func() context.Context { return context.WithValue(context.Background(), ctxKey{}, "tagged") }
	cancelledWith := func(cause error) context.Context {
		ctx, cancel := context.WithCancelCause(tagged())
		cancel(cause)
		return ctx
	}
	const (
		same       = "same"       // ctx itself, still live
		superseded = "superseded" // ctx itself, still cancelled
		fresh      = "fresh"      // a live ctx with ctx's values and postTimeout to run
	)
	tests := []struct {
		name string
		ctx  func(t *testing.T) context.Context
		want string
	}{
		{name: "live", want: same, ctx: func(t *testing.T) context.Context {
			ctx, cancel := context.WithCancel(tagged())
			t.Cleanup(cancel)
			return ctx
		}},
		{name: "live with a deadline", want: same, ctx: func(t *testing.T) context.Context {
			ctx, cancel := context.WithTimeout(tagged(), time.Hour)
			t.Cleanup(cancel)
			return ctx
		}},
		{name: "superseded", want: superseded, ctx: func(t *testing.T) context.Context { return cancelledWith(ErrSuperseded) }},
		{name: "superseded, wrapped", want: superseded, ctx: func(t *testing.T) context.Context {
			return cancelledWith(fmt.Errorf("push %s: %w", strings.Repeat("d", 40), ErrSuperseded))
		}},
		{name: "parent superseded", want: superseded, ctx: func(t *testing.T) context.Context {
			ctx, cancel := context.WithCancel(cancelledWith(ErrSuperseded))
			t.Cleanup(cancel)
			return ctx
		}},
		{name: "plain cancel", want: fresh, ctx: func(t *testing.T) context.Context {
			ctx, cancel := context.WithCancel(tagged())
			cancel()
			return ctx
		}},
		{name: "shutdown", want: fresh, ctx: func(t *testing.T) context.Context { return cancelledWith(errors.New("queue: shutting down")) }},
		{name: "deadline passed", want: fresh, ctx: func(t *testing.T) context.Context {
			ctx, cancel := context.WithDeadline(tagged(), time.Now().Add(-time.Second))
			t.Cleanup(cancel)
			return ctx
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tt.ctx(t)
			wantDeadline, _ := ctx.Deadline()
			start := time.Now()
			got, cancel := postContext(ctx)
			end := time.Now()
			if cancel == nil {
				t.Fatal("CancelFunc is nil")
			}
			deadline, _ := got.Deadline()

			switch tt.want {
			case same:
				if got != ctx || got.Err() != nil || !deadline.Equal(wantDeadline) {
					t.Errorf("got a different ctx (err %v, deadline %v), want the caller's, live, with deadline %v", got.Err(), deadline, wantDeadline)
				}
				// Each post calls it, so it must leave the caller's ctx alone.
				cancel()
				if ctx.Err() != nil {
					t.Errorf("the CancelFunc cancelled the caller's ctx: %v", ctx.Err())
				}
			case superseded:
				if got != ctx || got.Err() == nil || !errors.Is(context.Cause(got), ErrSuperseded) {
					t.Errorf("got ctx err %v, cause %v; want the caller's ctx, done, with cause ErrSuperseded", got.Err(), context.Cause(got))
				}
				cancel()
			case fresh:
				if got.Err() != nil || got.Value(ctxKey{}) != "tagged" {
					t.Errorf("got ctx err %v, value %v; want a live ctx with the caller's values", got.Err(), got.Value(ctxKey{}))
				}
				if deadline.Before(start.Add(wantPostTimeout)) || deadline.After(end.Add(wantPostTimeout)) {
					t.Errorf("deadline %v, want %v after a moment between %v and %v", deadline, wantPostTimeout, start, end)
				}
				cancel()
				if got.Err() == nil {
					t.Error("the CancelFunc left the fresh ctx live")
				}
			}
		})
	}
}

// TestMRReviewSettingsErrors checks that only a missing .police.yml falls back
// to the defaults: any other failure to read it stops the run before the diff.
func TestMRReviewSettingsErrors(t *testing.T) {
	refused := errors.New("403 Forbidden")
	const (
		reading = "review: reading .police.yml on main: "
		parsing = "review: target branch main: config: .police.yml: "
	)
	tests := []struct {
		name    string
		config  string
		fileErr error
		wantErr error  // an error the returned one must wrap
		prefix  string // how the returned error starts; "" when the defaults apply
		errText string // what else it must mention
	}{
		{name: "not found", fileErr: ErrNotFound},
		{name: "wrapped not found", fileErr: fmt.Errorf("fetching .police.yml: %w", ErrNotFound)},
		{name: "other error", fileErr: refused, wantErr: refused, prefix: reading, errText: "403 Forbidden"},
		{name: "invalid YAML", config: "enabled: maybe\n", prefix: parsing, errText: "maybe"},
		{name: "invalid value", config: "review:\n  min_severity: urgent\n", prefix: parsing, errText: "min_severity"},
		{name: "unknown key", config: "enable: true\n", prefix: parsing, errText: "enable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlatform(t, sixLines)
			p.config, p.fileErr = tt.config, tt.fileErr
			m := &fakeModel{replies: []fakeReply{sixFindings}}
			_, err := runMR(context.Background(), p, m)

			if tt.prefix == "" {
				if err != nil {
					t.Fatalf("err = %v, want the defaults to apply", err)
				}
				if got, want := commentPlaces(p.comments), []string{"c.go:4", "c.go:5", "c.go:6", "c.go:3"}; !slices.Equal(got, want) {
					t.Errorf("comments on %v, want %v as the defaults keep", got, want)
				}
				return
			}
			if err == nil || (tt.wantErr != nil && !errors.Is(err, tt.wantErr)) ||
				!strings.HasPrefix(err.Error(), tt.prefix) || !strings.Contains(err.Error(), tt.errText) {
				t.Errorf("err = %v, want one starting %q and mentioning %q", err, tt.prefix, tt.errText)
			}
			if want := []string{"MergeRequest", "File"}; !slices.Equal(p.calls, want) || len(m.reqs) != 0 {
				t.Errorf("calls = %v and %d model requests, want %v and none", p.calls, len(m.reqs), want)
			}
		})
	}
}

func TestMRReviewFetchErrors(t *testing.T) {
	boom := errors.New("502 Bad Gateway")
	for _, tt := range []struct {
		name   string
		set    func(*fakePlatform)
		calls  []string
		prefix string
	}{
		{"merge request", func(p *fakePlatform) { p.mrErr = boom }, []string{"MergeRequest"},
			"review: fetching the merge request: "},
		{"diff", func(p *fakePlatform) { p.diffErr = boom }, []string{"MergeRequest", "File", "Diff"},
			"review: fetching the diff: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlatform(t, twoFiles)
			tt.set(p)
			m := &fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}}
			res, err := runMR(context.Background(), p, m)
			if !errors.Is(err, boom) || !strings.HasPrefix(err.Error(), tt.prefix) {
				t.Errorf("err = %v, want %q wrapping %v", err, tt.prefix, boom)
			}
			if !slices.Equal(p.calls, tt.calls) || len(m.reqs) != 0 || len(res.Findings) != 0 {
				t.Errorf("calls = %v, %d model requests, result %+v; want %v and nothing else", p.calls, len(m.reqs), res, tt.calls)
			}
		})
	}
}

func TestMRReviewPostErrors(t *testing.T) {
	postErr := errors.New("POST discussions: 500")
	summaryErr := errors.New("PUT notes: 500")
	boom := errors.New("connection refused")

	t.Run("comments", func(t *testing.T) {
		// 3 of the 4 comments got through before the failure.
		p := newPlatform(t, sixLines)
		p.already, p.postErr = 1, postErr
		res, err := runMR(context.Background(), p, &fakeModel{replies: []fakeReply{sixFindings}})
		if !errors.Is(err, postErr) || !strings.HasPrefix(err.Error(), "review: posting comments: ") {
			t.Errorf("err = %v, want it to wrap %v", err, postErr)
		}
		if len(res.Findings) != 4 {
			t.Errorf("result = %+v, want the 4 findings", res)
		}
		// After a failure, how many were already there is unknown, so it isn't reported.
		checkSummary(t, p, defaultSummary(func(s *mrSummary) {
			s.Changed, s.Posted, s.BelowThreshold, s.PostFailed = 1, 3, 2, true
		}))
		for _, want := range []string{"- 3 new comments\n", "Some comments could not be posted"} {
			if !strings.Contains(p.summaries[0], want) {
				t.Errorf("summary lacks %q:\n%s", want, p.summaries[0])
			}
		}
		if strings.Contains(p.summaries[0], "already on this merge request") {
			t.Errorf("summary counts comments already posted, which a failure leaves unknown:\n%s", p.summaries[0])
		}
	})

	t.Run("summary", func(t *testing.T) {
		p := newPlatform(t, twoFiles)
		p.summaryErr = summaryErr
		_, err := runMR(context.Background(), p, &fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}})
		if !errors.Is(err, summaryErr) || !strings.HasPrefix(err.Error(), "review: posting the summary: ") {
			t.Errorf("err = %v, want it to wrap %v", err, summaryErr)
		}
		if len(p.comments) != 1 {
			t.Errorf("%d comments posted, want 1", len(p.comments))
		}
	})

	t.Run("everything", func(t *testing.T) {
		p := newPlatform(t, twoFiles)
		p.postErr, p.summaryErr = postErr, summaryErr
		_, err := runMR(context.Background(), p, &fakeModel{replies: []fakeReply{{text: onLine3}, {err: boom}}})
		for _, want := range []error{boom, postErr, summaryErr} {
			if !errors.Is(err, want) {
				t.Errorf("err = %v, want it to wrap %v", err, want)
			}
		}
		if want := []string{"MergeRequest", "File", "Diff", "PostComments", "PostSummary"}; !slices.Equal(p.calls, want) {
			t.Errorf("calls = %v, want %v", p.calls, want)
		}
	})
}

// TestMRReviewSummaryHidesErrors checks that error text, which can name
// internal hosts, stays in the returned error and out of the summary note.
func TestMRReviewSummaryHidesErrors(t *testing.T) {
	const host = "internal-host.example"
	p := newPlatform(t, twoFiles)
	p.postErr = errors.New("Post \"https://" + host + "/api/v4/discussions\": dial tcp: lookup " + host + ": no such host")
	m := &fakeModel{replies: []fakeReply{{text: onLine3}, {err: errors.New("Post \"http://" + host + ":11434/v1/chat/completions\": EOF")}}}

	_, err := runMR(context.Background(), p, m)
	if err == nil || !strings.Contains(err.Error(), host) {
		t.Errorf("err = %v, want the errors with their text", err)
	}
	if len(p.summaries) != 1 {
		t.Fatalf("%d summaries posted, want 1", len(p.summaries))
	}
	for _, leak := range []string{host, "no such host", "EOF", "dial tcp", "11434"} {
		if strings.Contains(p.summaries[0], leak) {
			t.Errorf("summary holds %q:\n%s", leak, p.summaries[0])
		}
	}
}

// TestMRReviewWarnings checks that keys .police.yml accepts but doesn't act on
// yet are logged, through the Reviewer's Log, and don't stop the review.
func TestMRReviewWarnings(t *testing.T) {
	p := newPlatform(t, twoFiles)
	p.config = "rules_file: RULES.md\nreview:\n  verify: true\n"
	m := &fakeModel{replies: []fakeReply{{text: onLine3}, {text: noFindings}}}
	var logs bytes.Buffer
	_, err := (&MRReview{Reviewer: &Reviewer{Model: m, Log: debugLog(&logs)}, Platform: p, ModelName: mrModel}).Run(context.Background(), mrRef)
	if err != nil || len(p.comments) != 1 {
		t.Fatalf("err = %v with %d comments, want the review to run", err, len(p.comments))
	}
	for _, key := range []string{"review.verify", "rules_file"} {
		if want := `level=WARN msg=".police.yml: ` + key + ` is not supported yet`; !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %q:\n%s", want, logs.String())
		}
	}
}
