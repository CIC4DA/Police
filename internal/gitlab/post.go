package gitlab

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/CIC4DA/police/internal/review"
)

// apiDiscussion is one thread on a merge request. A plain top-level note is a
// thread of one.
type apiDiscussion struct {
	Notes []apiNote `json:"notes"`
}

type apiNote struct {
	ID     int    `json:"id"`
	Body   string `json:"body"`
	System bool   `json:"system"` // written by GitLab itself, such as "added 1 commit"
	Author struct {
		ID int `json:"id"`
	} `json:"author"`
}

// position says where an inline comment goes, in the shape the discussions
// API takes.
type position struct {
	PositionType string `json:"position_type"` // always "text"
	BaseSHA      string `json:"base_sha"`
	StartSHA     string `json:"start_sha"`
	HeadSHA      string `json:"head_sha"`
	OldPath      string `json:"old_path"`
	NewPath      string `json:"new_path"`

	// Left out when 0: an added line has no old line number.
	NewLine int `json:"new_line,omitempty"`
	OldLine int `json:"old_line,omitempty"`
}

type discussionRequest struct {
	Body     string   `json:"body"`
	Position position `json:"position"`
}

type noteRequest struct {
	Body string `json:"body"`
}

// PostComments posts cs as inline comments on the lines they name, in order,
// and returns how many it posted.
//
// Each comment ends with a hidden marker holding its fingerprint. A comment
// whose fingerprint already ends one of the token user's notes is skipped, so
// a rerun posts only what is new; markers are counted as a multiset, so two
// comments sharing a fingerprint are both posted the first time.
//
// A comment GitLab rejects with 400, such as one on a line that isn't in the
// diff, is reported and the rest are still posted. Any other error stops it
// at once, with the count so far.
func (c *Client) PostComments(ctx context.Context, ref review.MRRef, refs review.DiffRefs, cs []review.Comment) (int, error) {
	if len(cs) == 0 {
		return 0, nil
	}
	p, err := mrPath(ref)
	if err != nil {
		return 0, err
	}
	if refs.BaseSHA == "" || refs.StartSHA == "" || refs.HeadSHA == "" {
		return 0, errors.New("gitlab: posting comments needs the diff's three commits")
	}
	for _, cm := range cs {
		if !validFingerprint(cm.Fingerprint) {
			return 0, fmt.Errorf("gitlab: the comment on %s line %d has fingerprint %q, want 16 hex digits", cm.Path, cm.Line, cm.Fingerprint)
		}
	}

	notes, err := c.ourNotes(ctx, ref)
	if err != nil {
		return 0, err
	}
	already := map[string]int{}
	for _, n := range notes {
		if fp, ok := endingFingerprint(n.Body); ok {
			already[fp]++
		}
	}

	posted := 0
	var rejected []error // comments GitLab refused, one at a time
	for _, cm := range cs {
		if already[cm.Fingerprint] > 0 {
			already[cm.Fingerprint]--
			continue
		}
		req := discussionRequest{
			Body: noteBody(cm.Body, markerPrefix+cm.Fingerprint+markerSuffix),
			Position: position{
				PositionType: "text",
				BaseSHA:      refs.BaseSHA,
				StartSHA:     refs.StartSHA,
				HeadSHA:      refs.HeadSHA,
				OldPath:      cmp.Or(cm.OldPath, cm.Path), // GitLab gives a new file the same old and new path
				NewPath:      cm.Path,
				NewLine:      cm.Line,
				OldLine:      cm.OldLine,
			},
		}
		_, _, err := c.do(ctx, request{method: http.MethodPost, path: p + "/discussions", body: req, limit: maxResponseSize})
		if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.StatusCode == http.StatusBadRequest {
			// Only this comment is wrong, so the rest still go.
			rejected = append(rejected, fmt.Errorf("gitlab: the comment on %s line %d: GitLab rejected its position: %w", cm.Path, cm.Line, err))
			continue
		}
		if err != nil {
			// Any other failure, such as the token or the network, would fail every comment.
			return posted, errors.Join(append(rejected, fmt.Errorf("gitlab: the comment on %s line %d: %w", cm.Path, cm.Line, err))...)
		}
		posted++
	}
	return posted, errors.Join(rejected...)
}

// PostSummary posts body as the merge request's summary note, or updates the
// note if an earlier run posted one, so there is only ever one. If a race
// left several, it updates the first.
func (c *Client) PostSummary(ctx context.Context, ref review.MRRef, body string) error {
	p, err := mrPath(ref)
	if err != nil {
		return err
	}
	notes, err := c.ourNotes(ctx, ref)
	if err != nil {
		return err
	}
	req := noteRequest{Body: noteBody(body, summaryMarker)}
	for _, n := range notes {
		if !isSummary(n.Body) {
			continue
		}
		_, _, err := c.do(ctx, request{method: http.MethodPut, path: p + "/notes/" + strconv.Itoa(n.ID), body: req, limit: maxResponseSize})
		if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.StatusCode != http.StatusNotFound {
			return err
		}
		break // deleted since the listing, so post a new one
	}
	_, _, err = c.do(ctx, request{method: http.MethodPost, path: p + "/notes", body: req, limit: maxResponseSize})
	return err
}

// ourNotes returns the notes on ref written by the token's user, oldest
// first, from every thread, replies included.
func (c *Client) ourNotes(ctx context.Context, ref review.MRRef) ([]apiNote, error) {
	p, err := mrPath(ref)
	if err != nil {
		return nil, err
	}
	user, err := c.currentUser(ctx)
	if err != nil {
		return nil, err
	}
	ds, err := getAll[apiDiscussion](ctx, c, p+"/discussions", maxPageSize)
	if err != nil {
		return nil, err
	}
	var ours []apiNote
	for _, d := range ds {
		for _, n := range d.Notes {
			if n.Author.ID == user && !n.System {
				ours = append(ours, n)
			}
		}
	}
	return ours, nil
}

// currentUser returns the ID of the token's user, asking GitLab only once.
func (c *Client) currentUser(ctx context.Context) (int, error) {
	c.mu.Lock()
	id := c.userID
	c.mu.Unlock()
	if id != 0 {
		return id, nil
	}

	data, _, err := c.do(ctx, request{method: http.MethodGet, path: "/user", limit: maxResponseSize})
	if err != nil {
		return 0, err
	}
	var u struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(data, &u); err != nil || u.ID <= 0 {
		return 0, fmt.Errorf("gitlab: GET /user: no user ID in the response (body: %q)", snippet(data))
	}

	c.mu.Lock()
	c.userID = u.ID
	c.mu.Unlock()
	return u.ID, nil
}

// noteBody returns body sanitised, then one blank line and marker, which must
// end the note for a rerun to find it.
func noteBody(body, marker string) string {
	return strings.TrimRight(sanitize(body), " \t\n") + "\n\n" + marker
}

// endingFingerprint returns the fingerprint in the marker that ends body, as
// PostComments appends it. A marker anywhere else, such as one quoted in a
// code block, doesn't count.
func endingFingerprint(body string) (string, bool) {
	fp, ok := strings.CutPrefix(lastLine(body), markerPrefix)
	if !ok {
		return "", false
	}
	fp, ok = strings.CutSuffix(fp, markerSuffix)
	if !ok || !validFingerprint(fp) {
		return "", false
	}
	return fp, true
}

// isSummary reports whether body ends with the summary marker.
func isSummary(body string) bool {
	return lastLine(body) == summaryMarker
}

// lastLine returns body's last line, ignoring trailing whitespace.
func lastLine(body string) string {
	body = strings.TrimRightFunc(body, unicode.IsSpace)
	return body[strings.LastIndexByte(body, '\n')+1:]
}

// validFingerprint reports whether fp is 16 lower-case hex digits, the shape
// the review gives every finding.
func validFingerprint(fp string) bool {
	if len(fp) != 16 {
		return false
	}
	for i := range len(fp) {
		if c := fp[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
