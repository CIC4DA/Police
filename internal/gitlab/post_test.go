package gitlab

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/CIC4DA/police/internal/gitlab/gitlabtest"
	"github.com/CIC4DA/police/internal/review"
)

// Lines of mixed.diff that GitLab accepts comments on.
var (
	// renamed-mod.txt (was renmod.txt): "+B" is new line 2, " c" is line 3 in both.
	addedLine   = review.Comment{Path: "renamed-mod.txt", OldPath: "renmod.txt", Line: 2, Body: "added", Fingerprint: "aaaaaaaaaaaaaaaa"}
	contextLine = review.Comment{Path: "renamed-mod.txt", OldPath: "renmod.txt", Line: 3, OldLine: 3, Body: "context", Fingerprint: "cccccccccccccccc"}
	// new.txt is a new file, so the comment has no OldPath.
	newFileLine = review.Comment{Path: "new.txt", Line: 2, Body: "new file", Fingerprint: "1111111111111111"}
	// "my file.txt": "+hello there" is new line 1.
	spacedLine = review.Comment{Path: "my file.txt", OldPath: "my file.txt", Line: 1, Body: "spaced", Fingerprint: "5555555555555555"}
)

func mixedServer(t *testing.T) (*gitlabtest.Server, *Client) {
	t.Helper()
	s := serveDiff(t, readFixture(t, "mixed.diff"))
	return s, newClient(t, s)
}

// postedDiscussion is the JSON of one POST .../discussions request.
type postedDiscussion struct {
	Body     string         `json:"body"`
	Position map[string]any `json:"position"`
}

func postedDiscussions(t *testing.T, s *gitlabtest.Server) []postedDiscussion {
	t.Helper()
	var out []postedDiscussion
	for _, r := range s.Requests() {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.Path, "/discussions") {
			continue
		}
		var d postedDiscussion
		if err := json.Unmarshal(r.Body, &d); err != nil {
			t.Fatalf("POST %s body %q: %v", r.RequestURI, r.Body, err)
		}
		out = append(out, d)
	}
	return out
}

func marker(fp string) string { return "<!-- police:fp:" + fp + " -->" }

func TestPostCommentsPositions(t *testing.T) {
	num := func(n int) any { return float64(n) } // JSON numbers decode as float64
	tests := []struct {
		name string
		c    review.Comment
		want map[string]any // position fields beyond position_type and the SHAs; a missing key must be absent or null
	}{
		{"added line", addedLine, map[string]any{"old_path": "renmod.txt", "new_path": "renamed-mod.txt", "new_line": num(2)}},
		{"context line", contextLine, map[string]any{"old_path": "renmod.txt", "new_path": "renamed-mod.txt", "new_line": num(3), "old_line": num(3)}},
		{"new file", newFileLine, map[string]any{"old_path": "new.txt", "new_path": "new.txt", "new_line": num(2)}},
		{"space in path", spacedLine, map[string]any{"old_path": "my file.txt", "new_path": "my file.txt", "new_line": num(1)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, c := mixedServer(t)
			n, err := c.PostComments(context.Background(), ref, testRefs, []review.Comment{tt.c})
			if err != nil || n != 1 {
				t.Fatalf("PostComments = %d, %v; want 1, nil", n, err)
			}
			ps := postedDiscussions(t, s)
			if len(ps) != 1 {
				t.Fatalf("sent %d POSTs, want 1", len(ps))
			}
			got := map[string]any{}
			for k, v := range ps[0].Position {
				if v != nil { // null is as good as absent
					got[k] = v
				}
			}
			want := map[string]any{"position_type": "text", "base_sha": testRefs.BaseSHA,
				"start_sha": testRefs.StartSHA, "head_sha": testRefs.HeadSHA}
			for k, v := range tt.want {
				want[k] = v
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("position:\n got %v\nwant %v", got, want)
			}
			if notes := s.Notes(project, ref.IID); len(notes) != 1 || notes[0].Position == nil {
				t.Errorf("GitLab holds %+v, want one diff note", notes)
			}
		})
	}
}

func TestPostCommentsRejected(t *testing.T) {
	notInDiff := review.Comment{Path: "renamed-mod.txt", OldPath: "renmod.txt", Line: 40, Body: "far away", Fingerprint: "4040404040404040"}
	staleRefs := testRefs
	staleRefs.HeadSHA = strings.Repeat("e", 40)
	tests := []struct {
		name  string
		refs  review.DiffRefs
		c     review.Comment
		names []string // the error must mention each
	}{
		{"line not in the diff", testRefs, notInDiff, []string{"renamed-mod.txt", "40"}},
		{"added line given an old line", testRefs, review.Comment{Path: "renamed-mod.txt", OldPath: "renmod.txt", Line: 2, OldLine: 2, Fingerprint: "2222222222222222"}, []string{"renamed-mod.txt"}},
		{"stale head SHA", staleRefs, addedLine, []string{"renamed-mod.txt"}},
		{"file not in the diff", testRefs, review.Comment{Path: "elsewhere.go", Line: 1, Fingerprint: "3333333333333333"}, []string{"elsewhere.go"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, c := mixedServer(t)
			n, err := c.PostComments(context.Background(), ref, tt.refs, []review.Comment{tt.c})
			if err == nil {
				t.Fatalf("PostComments = %d, nil; want GitLab's 400", n)
			}
			if apiErr := asAPIError(t, err); apiErr.StatusCode != http.StatusBadRequest {
				t.Errorf("StatusCode = %d, want 400", apiErr.StatusCode)
			}
			for _, name := range tt.names {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error %q should name %q", err, name)
				}
			}
			if n != 0 {
				t.Errorf("posted = %d, want 0", n)
			}
			if got := s.Count("POST", "/discussions"); got != 1 {
				t.Errorf("sent %d POSTs, want 1: a 400 is never retried", got)
			}
		})
	}
}

// One comment GitLab rejects doesn't cost the others: the rest are posted, the
// count is what landed, and the error says which comment failed.
func TestPostCommentsContinuesAfterRejection(t *testing.T) {
	bad := review.Comment{Path: "my file.txt", OldPath: "my file.txt", Line: 40, Body: "far away", Fingerprint: "4040404040404040"}
	s, c := mixedServer(t)
	n, err := c.PostComments(context.Background(), ref, testRefs, []review.Comment{addedLine, bad, newFileLine})
	if err == nil {
		t.Fatal("got no error with a rejected comment")
	}
	if n != 2 {
		t.Errorf("posted = %d, want 2", n)
	}
	if got := len(s.Notes(project, ref.IID)); n != got {
		t.Errorf("PostComments returned %d, but %d notes landed", n, got)
	}
	for _, want := range []string{"my file.txt", "40"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should name %q", err, want)
		}
	}
	if apiErr := asAPIError(t, err); apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("StatusCode = %d, want 400", apiErr.StatusCode)
	}
	if got := s.Count("POST", "/discussions"); got != 3 {
		t.Errorf("sent %d POSTs, want 3", got)
	}
}

// An error about the token or the server, not the comment, stops at once:
// the next comment would fail the same way.
func TestPostCommentsStopsOnAuthError(t *testing.T) {
	s, c := mixedServer(t)
	s.Queue("POST", "/discussions", gitlabtest.Response{Status: http.StatusUnauthorized, Body: `{"message":"401 Unauthorized"}`})
	n, err := c.PostComments(context.Background(), ref, testRefs, []review.Comment{addedLine, contextLine, newFileLine})
	if apiErr := asAPIError(t, err); apiErr.StatusCode != http.StatusUnauthorized {
		t.Errorf("StatusCode = %d, want 401", apiErr.StatusCode)
	}
	if n != 0 {
		t.Errorf("posted = %d, want 0", n)
	}
	if got := s.Count("POST", "/discussions"); got != 1 {
		t.Errorf("sent %d POSTs, want 1", got)
	}
}

func TestPostCommentsNone(t *testing.T) {
	for _, cs := range [][]review.Comment{nil, {}} {
		s, c := mixedServer(t)
		n, err := c.PostComments(context.Background(), ref, testRefs, cs)
		if n != 0 || err != nil {
			t.Errorf("PostComments(%#v) = %d, %v; want 0, nil", cs, n, err)
		}
		if reqs := s.Requests(); len(reqs) != 0 {
			t.Errorf("PostComments(%#v) sent %d requests, want none; the first was %s %s", cs, len(reqs), reqs[0].Method, reqs[0].RequestURI)
		}
	}
}

// Input the client can't post is refused before any request.
func TestPostCommentsBadInput(t *testing.T) {
	badFP := addedLine
	badFP.Fingerprint = "DEADBEEFDEADBEEF"
	shortFP := addedLine
	shortFP.Fingerprint = "abc"
	noHead := testRefs
	noHead.HeadSHA = ""
	tests := []struct {
		name string
		refs review.DiffRefs
		cs   []review.Comment
	}{
		{"upper-case fingerprint", testRefs, []review.Comment{addedLine, badFP}},
		{"short fingerprint", testRefs, []review.Comment{shortFP}},
		{"no head SHA", noHead, []review.Comment{addedLine}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, c := mixedServer(t)
			n, err := c.PostComments(context.Background(), ref, tt.refs, tt.cs)
			if err == nil || n != 0 {
				t.Errorf("PostComments = %d, %v; want 0 and an error", n, err)
			}
			if got := len(s.Requests()); got != 0 {
				t.Errorf("sent %d requests, want 0", got)
			}
		})
	}
}

func TestPostCommentsBody(t *testing.T) {
	s, c := mixedServer(t)
	cm := addedLine
	cm.Body = "**High** · bug: Off by one\n\nThe loop runs once too often.\n"
	if _, err := c.PostComments(context.Background(), ref, testRefs, []review.Comment{cm}); err != nil {
		t.Fatal(err)
	}
	// One blank line before the marker, however many newlines the body ends with.
	want := strings.TrimRight(sanitize(cm.Body), "\n") + "\n\n" + marker(cm.Fingerprint)
	if got := postedDiscussions(t, s)[0].Body; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if got := s.Notes(project, ref.IID)[0].Body; got != want {
		t.Errorf("GitLab holds %q, want %q", got, want)
	}
}

func TestPostCommentsDedupe(t *testing.T) {
	dup1 := addedLine
	dup1.Fingerprint = "eeeeeeeeeeeeeeee"
	dup2 := contextLine
	dup2.Fingerprint = "eeeeeeeeeeeeeeee"
	diffNote := func() *gitlabtest.Position {
		two := 2
		return &gitlabtest.Position{PositionType: "text", BaseSHA: testRefs.BaseSHA, StartSHA: testRefs.StartSHA,
			HeadSHA: testRefs.HeadSHA, OldPath: "renmod.txt", NewPath: "renamed-mod.txt", NewLine: &two}
	}

	tests := []struct {
		name  string
		seed  func(s *gitlabtest.Server)
		cs    []review.Comment
		first int // posted by the first run; a second run must post 0
	}{
		{"fresh", nil, []review.Comment{addedLine, contextLine, newFileLine}, 3},
		{"ours already there", func(s *gitlabtest.Server) {
			s.AddDiscussion(project, ref.IID, gitlabtest.Discussion{Notes: []gitlabtest.Note{
				{Body: "old\n\n" + marker(addedLine.Fingerprint), Position: diffNote()}}})
		}, []review.Comment{addedLine, contextLine}, 1},
		{"ours on page 2", func(s *gitlabtest.Server) {
			s.SetMaxPerPage(2)
			s.AddNote(project, ref.IID, 99, "LGTM")
			s.AddNote(project, ref.IID, 98, "please rebase")
			s.AddNote(project, ref.IID, 97, "ping")
			s.AddDiscussion(project, ref.IID, gitlabtest.Discussion{Notes: []gitlabtest.Note{
				{Body: "old\n\n" + marker(addedLine.Fingerprint), Position: diffNote()}}})
		}, []review.Comment{addedLine}, 0},
		{"ours as a reply in someone's thread", func(s *gitlabtest.Server) {
			s.AddDiscussion(project, ref.IID, gitlabtest.Discussion{Notes: []gitlabtest.Note{
				{Body: "is this right?", AuthorID: 99, Position: diffNote()},
				{Body: "old\n\n" + marker(addedLine.Fingerprint)},
			}})
		}, []review.Comment{addedLine}, 0},
		{"marker by another user", func(s *gitlabtest.Server) {
			s.AddDiscussion(project, ref.IID, gitlabtest.Discussion{Notes: []gitlabtest.Note{
				{Body: "copied\n\n" + marker(addedLine.Fingerprint), AuthorID: 99, Position: diffNote()}}})
		}, []review.Comment{addedLine}, 1},
		{"equal fingerprints", nil, []review.Comment{dup1, dup2}, 2},
		{"one of two equal fingerprints there", func(s *gitlabtest.Server) {
			s.AddDiscussion(project, ref.IID, gitlabtest.Discussion{Notes: []gitlabtest.Note{
				{Body: "old\n\n" + marker("eeeeeeeeeeeeeeee"), Position: diffNote()}}})
		}, []review.Comment{dup1, dup2}, 1},
		// Only the marker that ends a note counts: one quoted inside the text,
		// such as in a code fence, is not that note's fingerprint.
		{"marker mid-body, a different one at the end", func(s *gitlabtest.Server) {
			s.AddDiscussion(project, ref.IID, gitlabtest.Discussion{Notes: []gitlabtest.Note{
				{Body: "quote:\n```\n" + marker(addedLine.Fingerprint) + "\n```\n\n" + marker(contextLine.Fingerprint), Position: diffNote()}}})
		}, []review.Comment{addedLine, contextLine}, 1},
		{"marker only mid-body", func(s *gitlabtest.Server) {
			s.AddDiscussion(project, ref.IID, gitlabtest.Discussion{Notes: []gitlabtest.Note{
				{Body: "see " + marker(addedLine.Fingerprint) + " here\n\nand more", Position: diffNote()}}})
		}, []review.Comment{addedLine}, 1},
		{"marker in a system note", func(s *gitlabtest.Server) {
			s.AddDiscussion(project, ref.IID, gitlabtest.Discussion{IndividualNote: true, Notes: []gitlabtest.Note{
				{Body: "changed the description\n\n" + marker(addedLine.Fingerprint), System: true}}})
		}, []review.Comment{addedLine}, 1},
		{"trailing marker then whitespace", func(s *gitlabtest.Server) {
			s.AddDiscussion(project, ref.IID, gitlabtest.Discussion{Notes: []gitlabtest.Note{
				{Body: "old\n\n" + marker(addedLine.Fingerprint) + " \n\t\n", Position: diffNote()}}})
		}, []review.Comment{addedLine}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, c := mixedServer(t)
			if tt.seed != nil {
				tt.seed(s)
			}
			before := len(s.Notes(project, ref.IID))
			n, err := c.PostComments(context.Background(), ref, testRefs, tt.cs)
			if err != nil || n != tt.first {
				t.Fatalf("first run = %d, %v; want %d, nil", n, err, tt.first)
			}
			if got := len(s.Notes(project, ref.IID)) - before; got != tt.first {
				t.Errorf("first run added %d notes, want %d", got, tt.first)
			}
			n, err = c.PostComments(context.Background(), ref, testRefs, tt.cs)
			if err != nil || n != 0 {
				t.Errorf("second run = %d, %v; want 0, nil", n, err)
			}
			if got := s.Count("POST", "/discussions"); got != tt.first {
				t.Errorf("sent %d POSTs over both runs, want %d", got, tt.first)
			}
			if got := s.Count("GET", "/api/v4/user"); got != 1 {
				t.Errorf("fetched the user %d times over two runs, want 1 (cached)", got)
			}
		})
	}
}

func TestPostCommentsCurrentUser(t *testing.T) {
	// The token's owner is user 7, so notes by user 1 are someone else's.
	s, c := mixedServer(t)
	s.AddDiscussion(project, ref.IID, gitlabtest.Discussion{IndividualNote: true, Notes: []gitlabtest.Note{
		{Body: "x\n\n" + marker(addedLine.Fingerprint), AuthorID: 1}}})
	s.SetUser(gitlabtest.User{ID: 7, Username: "police"})
	n, err := c.PostComments(context.Background(), ref, testRefs, []review.Comment{addedLine})
	if err != nil || n != 1 {
		t.Fatalf("PostComments = %d, %v; want 1, nil", n, err)
	}
	if notes := s.Notes(project, ref.IID); notes[len(notes)-1].AuthorID != 7 {
		t.Errorf("the new note's author = %d, want 7", notes[len(notes)-1].AuthorID)
	}
}

const summaryMarkerText = "<!-- police:summary -->"

func TestPostSummary(t *testing.T) {
	s, c := mixedServer(t)
	first := "### Police review\n\nReviewed `01234567`: 3 changed files, 0 skipped.\n\nNo problems found."
	if err := c.PostSummary(context.Background(), ref, first); err != nil {
		t.Fatalf("first PostSummary: %v", err)
	}
	notes := s.Notes(project, ref.IID)
	if len(notes) != 1 || notes[0].Body != first+"\n\n"+summaryMarkerText || notes[0].Position != nil {
		t.Fatalf("after the first run GitLab holds %+v, want one note with the marker", notes)
	}
	id := notes[0].ID

	second := "### Police review\n\n- 1 new comment, 0 already on this merge request"
	if err := c.PostSummary(context.Background(), ref, second); err != nil {
		t.Fatalf("second PostSummary: %v", err)
	}
	notes = s.Notes(project, ref.IID)
	if len(notes) != 1 || notes[0].ID != id || notes[0].Body != second+"\n\n"+summaryMarkerText {
		t.Errorf("after the second run GitLab holds %+v, want note %d updated", notes, id)
	}
	if p, u := s.Count("POST", "/notes"), s.Count("PUT", "/notes/"+strconv.Itoa(id)); p != 1 || u != 1 {
		t.Errorf("sent %d POSTs and %d PUTs to note %d, want 1 and 1", p, u, id)
	}
}

// A summary deleted between the listing and the update gets a 404 on the PUT;
// the summary is then posted afresh rather than lost.
func TestPostSummaryPutNotFound(t *testing.T) {
	s, c := mixedServer(t)
	old := s.AddNote(project, ref.IID, 0, "old summary\n\n"+summaryMarkerText)
	s.Queue("PUT", "/notes/"+strconv.Itoa(old), gitlabtest.Response{Status: http.StatusNotFound, Body: `{"message":"404 Not found"}`})
	if err := c.PostSummary(context.Background(), ref, "new summary"); err != nil {
		t.Fatalf("PostSummary: %v", err)
	}
	if p, u := s.Count("POST", "/notes"), s.Count("PUT", ""); p != 1 || u != 1 {
		t.Errorf("sent %d POSTs and %d PUTs, want 1 and 1", p, u)
	}
	notes := s.Notes(project, ref.IID)
	if last := notes[len(notes)-1]; last.ID == old || last.Body != "new summary\n\n"+summaryMarkerText {
		t.Errorf("the newest note is %+v, want a new note with the new summary", last)
	}
}

// Only a 404 means the note is gone; any other refusal is an error, not a second note.
func TestPostSummaryPutOtherError(t *testing.T) {
	s, c := mixedServer(t)
	old := s.AddNote(project, ref.IID, 0, "old summary\n\n"+summaryMarkerText)
	s.Queue("PUT", "/notes/"+strconv.Itoa(old), gitlabtest.Response{Status: http.StatusForbidden, Body: `{"message":"403 Forbidden"}`})
	if err := c.PostSummary(context.Background(), ref, "new summary"); err == nil {
		t.Error("PostSummary gave no error after a 403 on the PUT")
	}
	if p := s.Count("POST", "/notes"); p != 0 {
		t.Errorf("sent %d POSTs after a 403, want 0", p)
	}
}

func TestPostSummaryFindsOurs(t *testing.T) {
	tests := []struct {
		name     string
		seed     func(s *gitlabtest.Server) (theirs int)
		wantPUT  bool
		wantNote int // notes when done
	}{
		{"another user's summary is ignored", func(s *gitlabtest.Server) int {
			return s.AddNote(project, ref.IID, 99, "fake\n\n"+summaryMarkerText)
		}, false, 2},
		{"ours on page 3", func(s *gitlabtest.Server) int {
			s.SetMaxPerPage(1)
			s.AddNote(project, ref.IID, 99, "LGTM")
			s.AddNote(project, ref.IID, 98, "nit")
			s.AddNote(project, ref.IID, 0, "old summary\n\n"+summaryMarkerText)
			return 0
		}, true, 3},
		{"our inline comment is not the summary", func(s *gitlabtest.Server) int {
			s.AddNote(project, ref.IID, 0, "a finding\n\n"+marker("aaaaaaaaaaaaaaaa"))
			return 0
		}, false, 2},
		{"our note with the summary marker mid-body", func(s *gitlabtest.Server) int {
			s.AddNote(project, ref.IID, 0, "```\n"+summaryMarkerText+"\n```\n\nnot a summary")
			return 0
		}, false, 2},
		{"our summary with trailing whitespace", func(s *gitlabtest.Server) int {
			s.AddNote(project, ref.IID, 0, "old summary\n\n"+summaryMarkerText+"\n \n")
			return 0
		}, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, c := mixedServer(t)
			theirs := tt.seed(s)
			before := s.Notes(project, ref.IID)
			if err := c.PostSummary(context.Background(), ref, "new summary"); err != nil {
				t.Fatalf("PostSummary: %v", err)
			}
			if got := s.Count("PUT", "") == 1; got != tt.wantPUT {
				t.Errorf("PUT sent = %v, want %v", got, tt.wantPUT)
			}
			after := s.Notes(project, ref.IID)
			if len(after) != tt.wantNote {
				t.Errorf("GitLab holds %d notes, want %d", len(after), tt.wantNote)
			}
			for i, n := range before {
				if n.ID == theirs && after[i].Body != n.Body {
					t.Errorf("the other user's note changed to %q", after[i].Body)
				}
			}
			var ours int
			for _, n := range after {
				if n.Body == "new summary\n\n"+summaryMarkerText {
					ours++
				}
			}
			if ours != 1 {
				t.Errorf("found %d notes with the new summary, want 1", ours)
			}
		})
	}
}
