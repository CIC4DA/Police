package gitlabtest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CIC4DA/police/internal/review"
)

const proj = "group/sub/project"

var refs = review.DiffRefs{BaseSHA: strings.Repeat("b", 40), StartSHA: strings.Repeat("c", 40), HeadSHA: strings.Repeat("d", 40)}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../diff/testdata/diffs/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// do sends one request to s and returns the status and body.
func do(t *testing.T, s *Server, method, path, token, contentType, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, s.URL()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, string(b)
}

func TestFilesFromGitDiff(t *testing.T) {
	got := FilesFromGitDiff(readFixture(t, "mixed.diff"))
	byPath := map[string]File{}
	for _, f := range got {
		byPath[f.NewPath] = f
	}
	if len(got) != 15 {
		t.Fatalf("got %d files, want 15", len(got))
	}
	tests := []struct {
		path string
		want File
	}{
		{"bin.png", File{OldPath: "bin.png", NewPath: "bin.png", Diff: "Binary files bin.png and bin.png differ\n"}},
		{"new.txt", File{OldPath: "new.txt", NewPath: "new.txt", NewFile: true, Diff: "@@ -0,0 +1,2 @@\n+brand new\n+second line\n"}},
		{"gone.txt", File{OldPath: "gone.txt", NewPath: "gone.txt", DeletedFile: true, Diff: "@@ -1 +0,0 @@\n-doomed\n"}},
		{"newname.txt", File{OldPath: "oldname.txt", NewPath: "newname.txt", RenamedFile: true}},
		{"exec.sh", File{OldPath: "exec.sh", NewPath: "exec.sh"}},
		{"café.go", File{OldPath: "café.go", NewPath: "café.go", Diff: "@@ -1 +1,3 @@\n package cafe\n+\n+func Brew() {}\n"}},
		{"my file.txt", File{OldPath: "my file.txt", NewPath: "my file.txt", Diff: "@@ -1 +1 @@\n-hello\n+hello there\n"}},
		{"renamed-mod.txt", File{OldPath: "renmod.txt", NewPath: "renamed-mod.txt", RenamedFile: true, Diff: "@@ -1,4 +1,4 @@\n a\n-b\n+B\n c\n d\n"}},
		{"crlf.txt", File{OldPath: "crlf.txt", NewPath: "crlf.txt", Diff: "@@ -1,3 +1,3 @@\n win1\r\n-win2\r\n+win2-CHANGED\r\n win3\r\n"}},
	}
	for _, tt := range tests {
		if f := byPath[tt.path]; !reflect.DeepEqual(f, tt.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tt.path, f, tt.want)
		}
	}
}

func TestAuthAndEncoding(t *testing.T) {
	s := New(t)
	s.AddMR(proj, 1, MR{Title: "T", Refs: refs})
	tests := []struct {
		name, path, token string
		status            int
		body              string
	}{
		{"ok", "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1", Token, 200, ""},
		{"no token", "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1", "", 401, `{"message":"401 Unauthorized"}`},
		{"wrong token", "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1", "nope", 401, `{"message":"401 Unauthorized"}`},
		{"raw slashes", "/api/v4/projects/group/sub/project/merge_requests/1", Token, 404, ""},
		{"double encoded", "/api/v4/projects/group%252Fsub%252Fproject/merge_requests/1", Token, 404, ""},
		{"no such MR", "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/2", Token, 404, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, _, body := do(t, s, "GET", tt.path, tt.token, "", "")
			if status != tt.status || (tt.body != "" && body != tt.body) {
				t.Errorf("got %d %s, want %d %s", status, body, tt.status, tt.body)
			}
		})
	}
	if got := s.Requests()[0].RequestURI; got != tests[0].path {
		t.Errorf("RequestURI = %q, want %q", got, tests[0].path)
	}
}

func TestRawFile(t *testing.T) {
	s := New(t)
	s.AddFile(proj, "main", "a/b.yml", []byte("x: 1\n"))
	tests := []struct {
		path   string
		status int
	}{
		{"/api/v4/projects/group%2Fsub%2Fproject/repository/files/a%2Fb.yml/raw?ref=main", 200},
		{"/api/v4/projects/group%2Fsub%2Fproject/repository/files/a/b.yml/raw?ref=main", 404},
		{"/api/v4/projects/group%2Fsub%2Fproject/repository/files/a%2Fb.yml/raw?ref=dev", 404},
		{"/api/v4/projects/group%2Fsub%2Fproject/repository/files/a%2Fb.yml/raw", 400},
	}
	for _, tt := range tests {
		if status, _, body := do(t, s, "GET", tt.path, Token, "", ""); status != tt.status || (status == 200 && body != "x: 1\n") {
			t.Errorf("%s: got %d %q, want %d", tt.path, status, body, tt.status)
		}
	}
}

func TestPagination(t *testing.T) {
	s := New(t)
	files := make([]File, 250)
	for i := range files {
		files[i] = File{OldPath: "f", NewPath: "f"}
	}
	s.AddMR(proj, 1, MR{Refs: refs, Files: files})
	base := "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1/diffs"
	tests := []struct {
		query          string
		max, n         int
		next, page, pp string
	}{
		{"", 100, 20, "2", "1", "20"},
		{"?per_page=100&page=3", 100, 50, "", "3", "100"},
		{"?per_page=500&page=1", 100, 100, "2", "1", "100"},
		{"?per_page=0&page=0", 100, 20, "2", "1", "20"},
		{"?per_page=100&page=9", 100, 0, "", "4", "100"},
		{"?per_page=100&page=2", 7, 7, "3", "2", "7"},
	}
	for _, tt := range tests {
		s.SetMaxPerPage(tt.max)
		_, h, body := do(t, s, "GET", base+tt.query, Token, "", "")
		var got []File
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		if len(got) != tt.n || h.Get("X-Next-Page") != tt.next || h.Get("X-Page") != tt.page || h.Get("X-Per-Page") != tt.pp {
			t.Errorf("%s: got %d items, next %q, page %q, per %q; want %d, %q, %q, %q", tt.query,
				len(got), h.Get("X-Next-Page"), h.Get("X-Page"), h.Get("X-Per-Page"), tt.n, tt.next, tt.page, tt.pp)
		}
		if _, ok := h["X-Next-Page"]; !ok {
			t.Errorf("%s: no X-Next-Page header", tt.query)
		}
	}
}

func TestPostDiscussionValidation(t *testing.T) {
	text := FilesFromGitDiff(readFixture(t, "mixed.diff"))
	pos := func(edit func(p map[string]any)) string {
		p := map[string]any{"position_type": "text", "base_sha": refs.BaseSHA, "start_sha": refs.StartSHA,
			"head_sha": refs.HeadSHA, "old_path": "renmod.txt", "new_path": "renamed-mod.txt"}
		edit(p)
		b, _ := json.Marshal(map[string]any{"body": "hi", "position": p})
		return string(b)
	}
	lines := func(oldLine, newLine any) func(map[string]any) {
		return func(p map[string]any) {
			if oldLine != nil {
				p["old_line"] = oldLine
			}
			if newLine != nil {
				p["new_line"] = newLine
			}
		}
	}
	tests := []struct {
		name, ct, body string
		status         int
	}{
		{"added", "application/json", pos(lines(nil, 2)), 201},
		{"removed", "application/json", pos(lines(2, nil)), 201},
		{"context", "application/json", pos(lines(3, 3)), 201},
		{"null old_line", "application/json", pos(func(p map[string]any) { p["new_line"], p["old_line"] = 2, nil }), 201},
		{"added with old_line", "application/json", pos(lines(2, 2)), 400},
		{"context without old_line", "application/json", pos(lines(nil, 3)), 400},
		{"context lines disagree", "application/json", pos(lines(3, 4)), 400},
		{"zero old_line", "application/json", pos(lines(0, 2)), 400},
		{"no lines", "application/json", pos(lines(nil, nil)), 400},
		{"line not in diff", "application/json", pos(lines(nil, 40)), 400},
		{"wrong head", "application/json", pos(func(p map[string]any) { p["head_sha"], p["new_line"] = refs.BaseSHA, 2 }), 400},
		{"wrong old_path", "application/json", pos(func(p map[string]any) { p["old_path"], p["new_line"] = "renamed-mod.txt", 2 }), 400},
		{"image", "application/json", pos(func(p map[string]any) { p["position_type"], p["new_line"] = "image", 2 }), 400},
		{"JSON without Content-Type", "", pos(lines(nil, 2)), 400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New(t)
			s.AddMR(proj, 1, MR{Refs: refs, Files: text})
			status, _, body := do(t, s, "POST", "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1/discussions", Token, tt.ct, tt.body)
			if status != tt.status {
				t.Fatalf("got %d %s, want %d", status, body, tt.status)
			}
			if status == 400 && tt.ct != "" && body != BadLineCode {
				t.Errorf("body = %s, want %s", body, BadLineCode)
			}
			wantNotes := 0
			if status == 201 {
				wantNotes = 1
			}
			if ns := s.Notes(proj, 1); len(ns) != wantNotes || (wantNotes == 1 && (ns[0].AuthorID != 1 || ns[0].Position == nil)) {
				t.Errorf("notes = %+v, want %d by user 1 with a position", ns, wantNotes)
			}
		})
	}
}

func TestNotes(t *testing.T) {
	s := New(t)
	s.AddMR(proj, 1, MR{Refs: refs})
	other := s.AddNote(proj, 1, 99, "theirs")
	base := "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1/notes"
	if status, _, body := do(t, s, "POST", base, Token, "application/json", `{"body":"ours"}`); status != 201 || !strings.Contains(body, `"username":"police-bot"`) {
		t.Fatalf("POST notes: %d %s", status, body)
	}
	ours := s.Notes(proj, 1)[1].ID
	if status, _, _ := do(t, s, "PUT", base+"/"+strconv.Itoa(ours), Token, "application/json", `{"body":"edited"}`); status != 200 {
		t.Errorf("PUT our note: %d", status)
	}
	if status, _, _ := do(t, s, "PUT", base+"/"+strconv.Itoa(other), Token, "application/json", `{"body":"x"}`); status != 403 {
		t.Errorf("PUT their note: %d, want 403", status)
	}
	if status, _, _ := do(t, s, "PUT", base+"/12345", Token, "application/json", `{"body":"x"}`); status != 404 {
		t.Errorf("PUT a missing note: %d, want 404", status)
	}
	ds := s.Discussions(proj, 1)
	if len(ds) != 2 || !ds[1].IndividualNote || ds[1].Notes[0].Body != "edited" || ds[0].Notes[0].AuthorID != 99 {
		t.Errorf("discussions = %+v", ds)
	}
	_, _, body := do(t, s, "GET", "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1/discussions", Token, "", "")
	if !strings.Contains(body, `"individual_note":true`) || !strings.Contains(body, `"id":99`) {
		t.Errorf("GET discussions = %s", body)
	}
	if n := s.Count("PUT", ""); n != 3 {
		t.Errorf("Count(PUT) = %d, want 3", n)
	}
}

func TestRefsFaults(t *testing.T) {
	s := New(t)
	s.AddMR(proj, 1, MR{Refs: refs, EmptyRefs: 2, HeadChanges: 1})
	mrPath := "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1"
	for i, want := range []string{`"diff_refs":null`, `"diff_refs":null`, refs.HeadSHA} {
		if _, _, body := do(t, s, "GET", mrPath, Token, "", ""); !strings.Contains(body, want) {
			t.Errorf("GET %d: %s, want %s", i+1, body, want)
		}
	}
	do(t, s, "GET", mrPath+"/diffs", Token, "", "")
	moved := s.Refs(proj, 1).HeadSHA
	if moved == refs.HeadSHA || len(moved) != 40 {
		t.Errorf("head after the first listing = %q, want a new 40-digit SHA", moved)
	}
	do(t, s, "GET", mrPath+"/diffs", Token, "", "")
	if got := s.Refs(proj, 1).HeadSHA; got != moved {
		t.Errorf("head after the second listing = %q, want it unchanged at %q", got, moved)
	}

	s.AddMR(proj, 2, MR{Refs: refs, EmptyStartSHA: 1})
	mr2 := "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/2"
	for i, want := range []string{`"start_sha":""`, `"start_sha":"` + refs.StartSHA + `"`} {
		if _, _, body := do(t, s, "GET", mr2, Token, "", ""); !strings.Contains(body, want) || !strings.Contains(body, refs.BaseSHA) {
			t.Errorf("GET %d: %s, want %s and the base SHA", i+1, body, want)
		}
	}
}

func TestPush(t *testing.T) {
	s := New(t)
	before := []File{{OldPath: "a.go", NewPath: "a.go", Diff: "@@ -1 +1,2 @@\n package a\n+var x = 1\n"}}
	s.AddMR(proj, 1, MR{Title: "T", Draft: true, Refs: refs, Files: before})
	theirs := s.AddNote(proj, 1, 99, "theirs")
	inline := s.AddDiscussion(proj, 1, Discussion{Notes: []Note{{Body: "on a line", Position: &Position{HeadSHA: refs.HeadSHA}}}})

	after := []File{{OldPath: "a.go", NewPath: "a.go", Diff: "@@ -1 +1,3 @@\n package a\n+var x = 1\n+var y = 2\n"}}
	head := s.Push(proj, 1, after)
	after[0].Diff = "changed by the caller" // the server must hold its own copy

	if head == refs.HeadSHA || len(head) != 40 || strings.Trim(head, "0123456789abcdef") != "" {
		t.Errorf("head = %q, want a new 40-hex-digit SHA", head)
	}
	want := review.DiffRefs{BaseSHA: refs.BaseSHA, StartSHA: refs.StartSHA, HeadSHA: head}
	if got := s.Refs(proj, 1); got != want {
		t.Errorf("refs = %+v, want %+v", got, want)
	}

	ds := s.Discussions(proj, 1)
	if len(ds) != 2 || ds[0].Notes[0].ID != theirs || ds[1].ID != inline.ID || ds[1].Notes[0].Position.HeadSHA != refs.HeadSHA {
		t.Errorf("discussions after the push = %+v, want both kept as they were", ds)
	}

	mrPath := "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1"
	_, _, body := do(t, s, "GET", mrPath, Token, "", "")
	if !strings.Contains(body, `"sha":"`+head+`"`) || !strings.Contains(body, `"head_sha":"`+head+`"`) || !strings.Contains(body, `"draft":true`) {
		t.Errorf("GET the merge request = %s, want head %s and still a draft", body, head)
	}
	_, _, body = do(t, s, "GET", mrPath+"/diffs", Token, "", "")
	var files []File
	if err := json.Unmarshal([]byte(body), &files); err != nil || len(files) != 1 || !strings.Contains(files[0].Diff, "+var y = 2") {
		t.Errorf("GET diffs = %s (err %v), want the pushed diff", body, err)
	}

	// A comment must now name the new head and a line of the new diff.
	line := 3
	pos := Position{PositionType: "text", BaseSHA: refs.BaseSHA, StartSHA: refs.StartSHA, HeadSHA: refs.HeadSHA, OldPath: "a.go", NewPath: "a.go", NewLine: &line}
	post := func(p Position) int {
		b, _ := json.Marshal(map[string]any{"body": "x", "position": p})
		status, _, _ := do(t, s, "POST", mrPath+"/discussions", Token, "application/json", string(b))
		return status
	}
	if status := post(pos); status != 400 {
		t.Errorf("POST at the old head: %d, want 400", status)
	}
	pos.HeadSHA = head
	if status := post(pos); status != 201 {
		t.Errorf("POST at the new head on the pushed line: %d, want 201", status)
	}

	if next := s.Push(proj, 1, nil); next == head || s.Refs(proj, 1).HeadSHA != next {
		t.Errorf("a second push gave head %q after %q, want a new one", next, head)
	}
	if n := len(s.Discussions(proj, 1)); n != 3 {
		t.Errorf("%d discussions after the second push, want 3", n)
	}
}

// fatalRecorder is the real test except that Fatalf only records its message,
// so a test can check what the server reports without ending.
type fatalRecorder struct {
	testing.TB
	fatal string
}

func (r *fatalRecorder) Fatalf(format string, args ...any) { r.fatal = fmt.Sprintf(format, args...) }

func TestPushMissingMR(t *testing.T) {
	rec := &fatalRecorder{TB: t}
	s := New(rec)
	s.AddMR(proj, 1, MR{Refs: refs})
	if head := s.Push("no/such", 1, nil); head != "" || !strings.Contains(rec.fatal, "no/such!1") {
		t.Errorf("Push on a missing merge request = %q, reported %q; want \"\" and a fatal error naming no/such!1", head, rec.fatal)
	}
	rec.fatal = ""
	if head := s.Push(proj, 2, nil); head != "" || !strings.Contains(rec.fatal, proj+"!2") {
		t.Errorf("Push on a missing number = %q, reported %q; want \"\" and a fatal error naming %s!2", head, rec.fatal, proj)
	}
	if got := s.Refs(proj, 1); got != refs {
		t.Errorf("refs of !1 = %+v, want them untouched", got)
	}
}

func TestQueue(t *testing.T) {
	s := New(t)
	s.AddMR(proj, 1, MR{Refs: refs})
	s.Queue("GET", "/merge_requests/1", Response{Status: 429, Header: http.Header{"Retry-After": {"1"}}, Body: `{"message":"slow down"}`})
	mrPath := "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1"
	if status, h, _ := do(t, s, "GET", mrPath, "", "", ""); status != 429 || h.Get("Retry-After") != "1" {
		t.Errorf("forced: %d, Retry-After %q", status, h.Get("Retry-After"))
	}
	if status, _, _ := do(t, s, "GET", mrPath, Token, "", ""); status != 200 {
		t.Errorf("after the queue: %d", status)
	}

	for _, c := range []*http.Client{http.DefaultClient, s.HTTPClient()} {
		s.Queue("GET", "/merge_requests/1", Response{Hang: true})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, "GET", s.URL()+mrPath, nil)
		start := time.Now()
		_, err := c.Do(req)
		cancel()
		if err == nil || time.Since(start) > 5*time.Second {
			t.Errorf("hang: err %v after %v", err, time.Since(start))
		}
	}
}

func TestHTTPClientKeepsEncoding(t *testing.T) {
	s := New(t)
	s.AddMR(proj, 1, MR{Title: "T", Refs: refs})
	req, _ := http.NewRequest("GET", "http://gitlab.test/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1", nil)
	req.Header.Set("PRIVATE-TOKEN", Token)
	res, err := s.HTTPClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || s.Requests()[0].RequestURI != "/api/v4/projects/group%2Fsub%2Fproject/merge_requests/1" {
		t.Errorf("got %d, RequestURI %q", res.StatusCode, s.Requests()[0].RequestURI)
	}
}
