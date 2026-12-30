// Package gitlabtest is an in-memory GitLab for tests. It serves the parts of
// the REST v4 API that Police uses, checks requests the way GitLab does, and
// records every request so a test can inspect what was sent.
package gitlabtest

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CIC4DA/police/internal/diff"
	"github.com/CIC4DA/police/internal/review"
)

// Token is the PRIVATE-TOKEN a new Server accepts.
const Token = "gitlabtest-token"

// BadLineCode is the body GitLab sends when a diff note's position doesn't
// name a line of the merge request's current diff.
const BadLineCode = `{"message":"400 (Bad request) \"Note {:line_code=>[\"can't be blank\", \"must be a valid line code\"]}\""}`

// User is a GitLab account.
type User struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
}

// MR is a merge request as the server holds it.
type MR struct {
	Title, WebURL, TargetBranch string
	Draft                       bool
	Refs                        review.DiffRefs
	Files                       []File

	// EmptyRefs is how many GETs of the merge request first answer
	// "diff_refs": null, as GitLab does while it builds a new diff; -1 is all.
	EmptyRefs int
	// EmptyStartSHA is how many GETs of the merge request answer diff_refs
	// with start_sha "" but base_sha and head_sha set; -1 is all. It counts
	// the same GETs as EmptyRefs.
	EmptyStartSHA int
	// HeadChanges is how many complete /diffs listings move head_sha on to a
	// new commit as they end; -1 is every listing.
	HeadChanges int
}

// File is one entry of GitLab's merge request diffs.
type File struct {
	OldPath       string `json:"old_path"`
	NewPath       string `json:"new_path"`
	Diff          string `json:"diff"` // the hunks only, from the first "@@"
	NewFile       bool   `json:"new_file"`
	RenamedFile   bool   `json:"renamed_file"`
	DeletedFile   bool   `json:"deleted_file"`
	GeneratedFile bool   `json:"generated_file"`
	TooLarge      bool   `json:"too_large"`
	Collapsed     bool   `json:"collapsed"`
}

// Position is where a diff note sits. A nil line is absent or null.
type Position struct {
	PositionType string `json:"position_type"`
	BaseSHA      string `json:"base_sha"`
	StartSHA     string `json:"start_sha"`
	HeadSHA      string `json:"head_sha"`
	OldPath      string `json:"old_path"`
	NewPath      string `json:"new_path"`
	OldLine      *int   `json:"old_line"`
	NewLine      *int   `json:"new_line"`
}

// Note is one note of a discussion.
type Note struct {
	ID       int // given by the server when 0
	Body     string
	AuthorID int // the current user when 0
	System   bool
	Position *Position // nil for a note that isn't on a diff line
}

// Discussion is a thread of notes. IndividualNote marks a plain top-level
// note, which is what POST /notes makes.
type Discussion struct {
	ID             string // given by the server when ""
	IndividualNote bool
	Notes          []Note
}

// Response is a reply the server sends in place of handling a request.
type Response struct {
	Status int
	Header http.Header // such as Retry-After
	Body   string
	Hang   bool // reply nothing until the client gives up
}

// Request is one request the server received.
type Request struct {
	Method     string
	RequestURI string // as sent, so the project path is still encoded
	Path       string // decoded
	Header     http.Header
	Body       []byte
}

// Server is a fake GitLab. Its methods are safe for concurrent use.
type Server struct {
	t    testing.TB
	done chan struct{} // closed at cleanup, to free hanging handlers

	mu         sync.Mutex
	srv        *httptest.Server
	token      string
	maxPerPage int
	user       User
	projects   map[string]*project
	lastID     int // the last note, discussion or commit number handed out
	forced     []forced
	requests   []Request
}

type project struct {
	mrs   map[int]*mergeRequest
	files map[[2]string][]byte // by branch and path
}

type mergeRequest struct {
	MR
	gets, listings int
	discussions    []*Discussion
}

type forced struct {
	method, suffix string
	resp           Response
}

// New returns an empty Server that accepts Token, with the current user
// {ID: 1, Username: "police-bot"}. It shuts down when the test ends.
func New(t testing.TB) *Server {
	s := &Server{
		t: t, done: make(chan struct{}), token: Token, maxPerPage: 100,
		user: User{ID: 1, Username: "police-bot"}, projects: map[string]*project{},
	}
	t.Cleanup(func() {
		close(s.done)
		s.mu.Lock()
		srv := s.srv
		s.mu.Unlock()
		if srv != nil {
			srv.Close()
		}
	})
	return s
}

// URL returns the instance root, such as "http://127.0.0.1:1234", starting the
// HTTP server on the first call.
func (s *Server) URL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv == nil {
		s.srv = httptest.NewServer(s)
	}
	return s.srv.URL
}

// HTTPClient returns a client that hands each request straight to the server,
// whatever host it names, with no network. Unlike URL it works inside a
// testing/synctest bubble, so retry waits take no real time; create the
// Server inside the bubble too.
func (s *Server) HTTPClient() *http.Client {
	return &http.Client{Transport: inProcess{s}}
}

type inProcess struct{ s *Server }

func (p inProcess) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return nil, err
		}
		body = b
	}
	sr := r.Clone(r.Context())
	sr.RequestURI = r.URL.RequestURI() // what a real transport puts on the wire
	sr.Body = io.NopCloser(bytes.NewReader(body))
	sr.ContentLength = int64(len(body))
	rec := httptest.NewRecorder()
	p.s.ServeHTTP(rec, sr)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	res := rec.Result()
	res.Request = r
	return res, nil
}

// SetToken changes the PRIVATE-TOKEN the server accepts.
func (s *Server) SetToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
}

// SetUser changes the current user: the token's owner, and the author of
// everything posted.
func (s *Server) SetUser(u User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.user = u
}

// SetMaxPerPage caps per_page below GitLab's 100, so a few items span pages.
func (s *Server) SetMaxPerPage(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxPerPage = n
}

// AddMR adds or replaces the merge request project!iid.
func (s *Server) AddMR(project string, iid int, mr MR) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mr.Files = slices.Clone(mr.Files)
	s.project(project).mrs[iid] = &mergeRequest{MR: mr}
}

// Push gives project!iid a new head commit whose diff is files and returns its
// SHA, keeping the base and start commits, the draft flag and the discussions.
func (s *Server) Push(project string, iid int, files []File) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	mr := s.mr(project, iid)
	if mr == nil {
		s.t.Fatalf("gitlabtest: Push: no merge request %s!%d", project, iid)
		return ""
	}
	mr.Refs.HeadSHA = s.nextHex()
	mr.Files = slices.Clone(files)
	return mr.Refs.HeadSHA
}

// AddFile adds a file to branch of project, served raw by GET .../repository/files.
func (s *Server) AddFile(project, branch, path string, content []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.project(project).files[[2]string{branch, path}] = slices.Clone(content)
}

// AddDiscussion adds d to project!iid and returns it with its IDs filled in.
func (s *Server) AddDiscussion(project string, iid int, d Discussion) Discussion {
	s.mu.Lock()
	defer s.mu.Unlock()
	mr := s.mr(project, iid)
	if mr == nil {
		s.t.Fatalf("gitlabtest: AddDiscussion: no merge request %s!%d", project, iid)
		return Discussion{}
	}
	if d.ID == "" {
		d.ID = s.nextHex()
	}
	d.Notes = slices.Clone(d.Notes)
	for i := range d.Notes {
		if d.Notes[i].ID == 0 {
			s.lastID++
			d.Notes[i].ID = s.lastID
		}
		d.Notes[i].AuthorID = cmp.Or(d.Notes[i].AuthorID, s.user.ID)
	}
	mr.discussions = append(mr.discussions, &d)
	return copyDiscussion(&d)
}

// AddNote adds a top-level note by authorID to project!iid and returns its ID.
func (s *Server) AddNote(project string, iid, authorID int, body string) int {
	d := s.AddDiscussion(project, iid, Discussion{IndividualNote: true, Notes: []Note{{Body: body, AuthorID: authorID}}})
	return d.Notes[0].ID
}

// Queue makes the next requests whose method is method and whose decoded path
// ends in suffix get rs, in order, instead of being handled.
func (s *Server) Queue(method, suffix string, rs ...Response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rs {
		s.forced = append(s.forced, forced{method, suffix, r})
	}
}

// Requests returns every request received so far, in order.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Count returns how many requests received so far have method ("" for any)
// and a decoded path ending in suffix.
func (s *Server) Count(method, suffix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.requests {
		if (method == "" || r.Method == method) && strings.HasSuffix(r.Path, suffix) {
			n++
		}
	}
	return n
}

// Discussions returns project!iid's discussions, oldest first.
func (s *Server) Discussions(project string, iid int) []Discussion {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ds []Discussion
	if mr := s.mr(project, iid); mr != nil {
		for _, d := range mr.discussions {
			ds = append(ds, copyDiscussion(d))
		}
	}
	return ds
}

// Notes returns every note of project!iid, oldest first.
func (s *Server) Notes(project string, iid int) []Note {
	var ns []Note
	for _, d := range s.Discussions(project, iid) {
		ns = append(ns, d.Notes...)
	}
	return ns
}

// Refs returns project!iid's current diff refs.
func (s *Server) Refs(project string, iid int) review.DiffRefs {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mr := s.mr(project, iid); mr != nil {
		return mr.Refs
	}
	return review.DiffRefs{}
}

func copyDiscussion(d *Discussion) Discussion {
	c := *d
	c.Notes = slices.Clone(d.Notes)
	for i, n := range c.Notes {
		if n.Position != nil {
			p := *n.Position
			c.Notes[i].Position = &p
		}
	}
	return c
}

// project returns the project at path, making it if need be. s.mu must be held.
func (s *Server) project(path string) *project {
	p := s.projects[path]
	if p == nil {
		p = &project{mrs: map[int]*mergeRequest{}, files: map[[2]string][]byte{}}
		s.projects[path] = p
	}
	return p
}

// mr returns project!iid, or nil. s.mu must be held.
func (s *Server) mr(project string, iid int) *mergeRequest {
	if p := s.projects[project]; p != nil {
		return p.mrs[iid]
	}
	return nil
}

// nextHex returns a new 40-hex-digit ID, the shape of discussion IDs and SHAs.
func (s *Server) nextHex() string {
	s.lastID++
	return fmt.Sprintf("%040x", 0xc0ffee000000+s.lastID)
}

// reply is a response worked out under s.mu and written after it is released.
type reply struct {
	status int
	header http.Header
	body   []byte
	hang   bool
}

func jsonReply(status int, v any) reply {
	b, err := json.Marshal(v)
	if err != nil {
		panic("gitlabtest: " + err.Error())
	}
	return reply{status: status, header: http.Header{"Content-Type": {"application/json"}}, body: b}
}

func message(status int, msg string) reply {
	return jsonReply(status, map[string]string{"message": msg})
}

func errorReply(status int, msg string) reply {
	return jsonReply(status, map[string]string{"error": msg})
}

// ServeHTTP handles one API request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rep := s.handle(r, body)
	if rep.hang {
		select {
		case <-r.Context().Done():
		case <-s.done:
		}
		return
	}
	for k, v := range rep.header {
		w.Header()[k] = v
	}
	w.WriteHeader(rep.status)
	w.Write(rep.body)
}

func (s *Server) handle(r *http.Request, body []byte) reply {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, Request{
		Method: r.Method, RequestURI: r.RequestURI, Path: r.URL.Path, Header: r.Header.Clone(), Body: body,
	})
	for i, f := range s.forced {
		if f.method == r.Method && strings.HasSuffix(r.URL.Path, f.suffix) {
			s.forced = slices.Delete(s.forced, i, i+1)
			h := f.resp.Header.Clone()
			if h == nil {
				h = http.Header{}
			}
			if h.Get("Content-Type") == "" {
				h.Set("Content-Type", "application/json")
			}
			return reply{status: f.resp.Status, header: h, body: []byte(f.resp.Body), hang: f.resp.Hang}
		}
	}

	if r.Header.Get("PRIVATE-TOKEN") != s.token {
		return message(http.StatusUnauthorized, "401 Unauthorized")
	}
	// Route on the raw URI: GitLab wants the project and file path each
	// encoded as one segment, and r.URL.Path would hide a raw "/".
	uri, _, _ := strings.Cut(r.RequestURI, "?")
	rest, ok := strings.CutPrefix(uri, "/api/v4/")
	if !ok {
		return errorReply(http.StatusNotFound, "404 Not Found")
	}
	if rest == "user" {
		if r.Method != http.MethodGet {
			return errorReply(http.StatusMethodNotAllowed, "405 Not Allowed")
		}
		return jsonReply(http.StatusOK, s.userJSON(s.user.ID))
	}
	rest, ok = strings.CutPrefix(rest, "projects/")
	if !ok {
		return errorReply(http.StatusNotFound, "404 Not Found")
	}
	rawID, rest, _ := strings.Cut(rest, "/")
	id, err := url.PathUnescape(rawID)
	p := s.projects[id]
	if err != nil || p == nil {
		return message(http.StatusNotFound, "404 Project Not Found")
	}
	segs := strings.Split(rest, "/")
	for i, seg := range segs {
		if segs[i], err = url.PathUnescape(seg); err != nil {
			return errorReply(http.StatusBadRequest, "bad path")
		}
	}

	if len(segs) == 4 && segs[0] == "repository" && segs[1] == "files" && segs[3] == "raw" {
		return s.rawFile(r, p, segs[2])
	}
	if len(segs) < 2 || segs[0] != "merge_requests" {
		return errorReply(http.StatusNotFound, "404 Not Found")
	}
	iid, err := strconv.Atoi(segs[1])
	mr := p.mrs[iid]
	if err != nil || mr == nil {
		return message(http.StatusNotFound, "404 Not found")
	}
	route := r.Method + " " + strings.Join(segs[2:], "/")
	switch {
	case route == "GET ":
		return s.getMR(mr)
	case route == "GET diffs":
		return s.listDiffs(r, mr)
	case route == "GET discussions":
		return s.listDiscussions(r, iid, mr)
	case route == "POST discussions":
		return s.postDiscussion(r, body, iid, mr)
	case route == "GET notes":
		return s.listNotes(r, iid, mr)
	case route == "POST notes":
		return s.postNote(r, body, iid, mr)
	case len(segs) == 4 && segs[2] == "notes" && r.Method == http.MethodPut:
		return s.putNote(r, body, iid, mr, segs[3])
	}
	return errorReply(http.StatusNotFound, "404 Not Found")
}

func (s *Server) rawFile(r *http.Request, p *project, path string) reply {
	if r.Method != http.MethodGet {
		return errorReply(http.StatusMethodNotAllowed, "405 Not Allowed")
	}
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		return errorReply(http.StatusBadRequest, "ref is missing")
	}
	content, ok := p.files[[2]string{ref, path}]
	if !ok {
		return message(http.StatusNotFound, "404 File Not Found")
	}
	return reply{status: http.StatusOK, header: http.Header{"Content-Type": {"text/plain; charset=utf-8"}}, body: content}
}

func (s *Server) getMR(mr *mergeRequest) reply {
	mr.gets++
	var refs any
	if mr.EmptyRefs >= 0 && mr.gets > mr.EmptyRefs {
		start := mr.Refs.StartSHA
		if mr.EmptyStartSHA < 0 || mr.gets <= mr.EmptyStartSHA {
			start = ""
		}
		refs = map[string]string{"base_sha": mr.Refs.BaseSHA, "start_sha": start, "head_sha": mr.Refs.HeadSHA}
	}
	return jsonReply(http.StatusOK, map[string]any{
		"title": mr.Title, "web_url": mr.WebURL, "target_branch": mr.TargetBranch,
		"draft": mr.Draft, "work_in_progress": mr.Draft, "state": "opened", "sha": mr.Refs.HeadSHA,
		"diff_refs": refs,
	})
}

func (s *Server) listDiffs(r *http.Request, mr *mergeRequest) reply {
	h := http.Header{}
	lo, hi := s.page(r, h, len(mr.Files))
	if h.Get("X-Next-Page") == "" { // the listing is complete
		if mr.HeadChanges < 0 || mr.listings < mr.HeadChanges {
			mr.Refs.HeadSHA = s.nextHex()
		}
		mr.listings++
	}
	rep := jsonReply(http.StatusOK, mr.Files[lo:hi])
	merge(rep.header, h)
	return rep
}

func (s *Server) listDiscussions(r *http.Request, iid int, mr *mergeRequest) reply {
	h := http.Header{}
	lo, hi := s.page(r, h, len(mr.discussions))
	out := []map[string]any{}
	for _, d := range mr.discussions[lo:hi] {
		notes := []map[string]any{}
		for _, n := range d.Notes {
			notes = append(notes, s.noteJSON(n, iid))
		}
		out = append(out, map[string]any{"id": d.ID, "individual_note": d.IndividualNote, "notes": notes})
	}
	rep := jsonReply(http.StatusOK, out)
	merge(rep.header, h)
	return rep
}

func (s *Server) listNotes(r *http.Request, iid int, mr *mergeRequest) reply {
	var all []Note
	for _, d := range mr.discussions {
		all = append(all, d.Notes...)
	}
	slices.Reverse(all) // GitLab lists notes newest first
	h := http.Header{}
	lo, hi := s.page(r, h, len(all))
	out := []map[string]any{}
	for _, n := range all[lo:hi] {
		out = append(out, s.noteJSON(n, iid))
	}
	rep := jsonReply(http.StatusOK, out)
	merge(rep.header, h)
	return rep
}

// params are the fields a note request may carry.
type params struct {
	Body     *string   `json:"body"`
	Position *Position `json:"position"`
}

// parseParams reads a JSON or form body as Grape does: JSON only when the
// Content-Type says so.
func parseParams(r *http.Request, body []byte) (params, *reply) {
	var p params
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch mt {
	case "application/json":
		if err := json.Unmarshal(body, &p); err != nil {
			rep := errorReply(http.StatusBadRequest, "body is invalid JSON: "+err.Error())
			return p, &rep
		}
	case "application/x-www-form-urlencoded":
		if v, err := url.ParseQuery(string(body)); err == nil && v.Has("body") {
			b := v.Get("body")
			p.Body = &b
		}
	}
	if p.Body == nil {
		rep := errorReply(http.StatusBadRequest, "body is missing")
		return p, &rep
	}
	if *p.Body == "" {
		rep := message(http.StatusBadRequest, `400 (Bad request) "Note {:note=>[\"can't be blank\"]}"`)
		return p, &rep
	}
	return p, nil
}

func (s *Server) postDiscussion(r *http.Request, body []byte, iid int, mr *mergeRequest) reply {
	p, bad := parseParams(r, body)
	if bad != nil {
		return *bad
	}
	if p.Position != nil {
		if why := checkPosition(*p.Position, mr); why != "" {
			s.t.Logf("gitlabtest: rejected position %+v: %s", *p.Position, why)
			return reply{status: http.StatusBadRequest, header: http.Header{"Content-Type": {"application/json"}}, body: []byte(BadLineCode)}
		}
	}
	s.lastID++
	n := Note{ID: s.lastID, Body: *p.Body, AuthorID: s.user.ID, Position: p.Position}
	d := &Discussion{ID: s.nextHex(), Notes: []Note{n}}
	mr.discussions = append(mr.discussions, d)
	return jsonReply(http.StatusCreated, map[string]any{
		"id": d.ID, "individual_note": false, "notes": []map[string]any{s.noteJSON(n, iid)},
	})
}

func (s *Server) postNote(r *http.Request, body []byte, iid int, mr *mergeRequest) reply {
	p, bad := parseParams(r, body)
	if bad != nil {
		return *bad
	}
	s.lastID++
	n := Note{ID: s.lastID, Body: *p.Body, AuthorID: s.user.ID}
	mr.discussions = append(mr.discussions, &Discussion{ID: s.nextHex(), IndividualNote: true, Notes: []Note{n}})
	return jsonReply(http.StatusCreated, s.noteJSON(n, iid))
}

func (s *Server) putNote(r *http.Request, body []byte, iid int, mr *mergeRequest, rawID string) reply {
	id, err := strconv.Atoi(rawID)
	var n *Note
	for _, d := range mr.discussions {
		for i := range d.Notes {
			if d.Notes[i].ID == id {
				n = &d.Notes[i]
			}
		}
	}
	if err != nil || n == nil {
		return message(http.StatusNotFound, "404 Not found")
	}
	if n.AuthorID != s.user.ID {
		return message(http.StatusForbidden, "403 Forbidden")
	}
	p, bad := parseParams(r, body)
	if bad != nil {
		return *bad
	}
	n.Body = *p.Body
	return jsonReply(http.StatusOK, s.noteJSON(*n, iid))
}

// checkPosition says why GitLab would refuse pos on mr, or returns "" if it
// would take it: the SHAs must be the current ones, the paths a served file's,
// and the lines one line of that file's diff.
func checkPosition(pos Position, mr *mergeRequest) string {
	if pos.PositionType != "text" {
		return fmt.Sprintf("position_type %q is not \"text\"", pos.PositionType)
	}
	if pos.BaseSHA != mr.Refs.BaseSHA || pos.StartSHA != mr.Refs.StartSHA || pos.HeadSHA != mr.Refs.HeadSHA {
		return fmt.Sprintf("SHAs are not the current diff_refs %+v", mr.Refs)
	}
	i := slices.IndexFunc(mr.Files, func(f File) bool { return f.OldPath == pos.OldPath && f.NewPath == pos.NewPath })
	if i < 0 {
		return "no file in the diff has these old_path and new_path"
	}
	if !hasLine(mr.Files[i], pos.OldLine, pos.NewLine) {
		return "old_line and new_line name no line of the file's diff"
	}
	return ""
}

// hasLine reports whether oldLine and newLine name a line of f's diff by
// GitLab's rules: an added line by newLine only, a removed line by oldLine
// only, and a context line by both.
func hasLine(f File, oldLine, newLine *int) bool {
	fds, err := diff.Parse(strings.NewReader("diff --git a/x b/x\n" + f.Diff))
	if err != nil || len(fds) != 1 || (oldLine == nil && newLine == nil) {
		return false
	}
	for _, h := range fds[0].Hunks {
		for _, l := range h.Lines {
			switch {
			case oldLine == nil:
				if l.Kind == diff.LineAdded && l.NewNum == *newLine {
					return true
				}
			case newLine == nil:
				if l.Kind == diff.LineRemoved && l.OldNum == *oldLine {
					return true
				}
			default:
				if l.Kind == diff.LineContext && l.OldNum == *oldLine && l.NewNum == *newLine {
					return true
				}
			}
		}
	}
	return false
}

// page reads per_page and page as GitLab does, sets its pagination headers on
// h, and returns the bounds of the page among n items.
func (s *Server) page(r *http.Request, h http.Header, n int) (lo, hi int) {
	q := r.URL.Query()
	per, err := strconv.Atoi(q.Get("per_page"))
	if err != nil || per < 1 {
		per = 20
	}
	per = min(per, 100, s.maxPerPage)
	pg, err := strconv.Atoi(q.Get("page"))
	if err != nil || pg < 1 {
		pg = 1
	}
	pages := max((n+per-1)/per, 1)
	pg = min(pg, pages+1)
	lo = min((pg-1)*per, n)
	hi = min(lo+per, n)
	next, prev := "", ""
	if pg < pages {
		next = strconv.Itoa(pg + 1)
	}
	if pg > 1 {
		prev = strconv.Itoa(pg - 1)
	}
	h.Set("X-Page", strconv.Itoa(pg))
	h.Set("X-Per-Page", strconv.Itoa(per))
	h.Set("X-Next-Page", next)
	h.Set("X-Prev-Page", prev)
	h.Set("X-Total", strconv.Itoa(n))
	h.Set("X-Total-Pages", strconv.Itoa(pages))
	return lo, hi
}

func merge(dst, src http.Header) {
	for k, v := range src {
		dst[k] = v
	}
}

func (s *Server) userJSON(id int) map[string]any {
	name := "user" + strconv.Itoa(id)
	if id == s.user.ID {
		name = s.user.Username
	}
	return map[string]any{"id": id, "username": name, "name": name, "state": "active"}
}

// created is the fixed time notes are dated from, so replies are repeatable.
var created = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func (s *Server) noteJSON(n Note, iid int) map[string]any {
	at := created.Add(time.Duration(n.ID) * time.Second).Format(time.RFC3339)
	j := map[string]any{
		"id": n.ID, "type": nil, "body": n.Body, "author": s.userJSON(n.AuthorID), "system": n.System,
		"created_at": at, "updated_at": at, "noteable_type": "MergeRequest", "noteable_iid": iid,
		"resolvable": n.Position != nil,
	}
	if n.Position != nil {
		j["type"] = "DiffNote"
		j["position"] = n.Position
	}
	return j
}

// FilesFromGitDiff turns the output of "git diff" into the entries GitLab's
// /diffs would list for it: each diff starts at its first "@@", a binary file
// reads "Binary files <old> and <new> differ", and a file with no hunks, such
// as a pure rename, has an empty diff. It panics if gitDiff doesn't parse.
func FilesFromGitDiff(gitDiff string) []File {
	fds, err := diff.Parse(strings.NewReader(gitDiff))
	if err != nil {
		panic("gitlabtest: FilesFromGitDiff: " + err.Error())
	}
	// Split at each "diff --git" line; a hunk line never starts with one.
	var sections [][]string
	for _, line := range strings.SplitAfter(gitDiff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			sections = append(sections, nil)
		}
		if len(sections) > 0 {
			sections[len(sections)-1] = append(sections[len(sections)-1], line)
		}
	}
	if len(sections) != len(fds) {
		panic(fmt.Sprintf("gitlabtest: FilesFromGitDiff: %d file sections but %d parsed files", len(sections), len(fds)))
	}

	files := make([]File, len(fds))
	for i, fd := range fds {
		// GitLab names both paths of a new or deleted file.
		f := File{OldPath: cmp.Or(fd.OldPath, fd.NewPath), NewPath: cmp.Or(fd.NewPath, fd.OldPath)}
		lines := sections[i]
		hunks := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "@@") })
		if hunks < 0 {
			hunks = len(lines)
		}
		for _, l := range lines[:hunks] {
			switch {
			case strings.HasPrefix(l, "new file mode "):
				f.NewFile = true
			case strings.HasPrefix(l, "deleted file mode "):
				f.DeletedFile = true
			case strings.HasPrefix(l, "rename from "):
				f.RenamedFile = true
			}
		}
		if fd.IsBinary {
			f.Diff = "Binary files " + f.OldPath + " and " + f.NewPath + " differ\n"
		} else {
			f.Diff = strings.Join(lines[hunks:], "")
		}
		files[i] = f
	}
	return files
}
