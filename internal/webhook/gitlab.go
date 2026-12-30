package webhook

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/CIC4DA/police/internal/queue"
	"github.com/CIC4DA/police/internal/review"
)

// The X-Gitlab-Event values that can ask for a review. Internal notes, and
// notes on a confidential issue, come as Confidential Note Hook.
const (
	mergeRequestHook     = "Merge Request Hook"
	noteHook             = "Note Hook"
	confidentialNoteHook = "Confidential Note Hook"
)

// reviewCommand is the note line that asks for a review.
const reviewCommand = "/police review"

// The hidden markers that end the notes Police posts. internal/gitlab escapes
// "<!--" in everything else it posts, so a note holding one is Police's own.
const (
	fpMarker      = "<!-- police:fp:"
	summaryMarker = "<!-- police:summary -->"
)

// These stand in for encoding/json's errors, which can quote bytes of the
// body, so they are safe to log.
var (
	errNotEvent = errors.New("the body is not JSON of the event's shape")
	errNoMR     = errors.New("the event names no project or merge request")
)

// verdict is what an event asks for: job, or no review for the reason ignore.
type verdict struct {
	job    queue.Job
	action string // the event's action, for logs
	ignore string // why no review is wanted; "" to queue job
}

type project struct {
	Path string `json:"path_with_namespace"`
}

type commit struct {
	ID string `json:"id"`
}

// mrEvent holds the parts of a Merge Request Hook that Police uses.
type mrEvent struct {
	Project project `json:"project"`
	Attrs   struct {
		IID        int    `json:"iid"`
		Action     string `json:"action"`
		State      string `json:"state"`
		OldRev     string `json:"oldrev"` // set only when the update is a push
		LastCommit commit `json:"last_commit"`
	} `json:"object_attributes"`
	Changes struct {
		Draft *struct {
			Previous bool `json:"previous"`
			Current  bool `json:"current"`
		} `json:"draft"` // nil unless the draft flag changed
	} `json:"changes"`
}

// noteEvent holds the parts of a Note Hook that Police uses.
type noteEvent struct {
	Project project `json:"project"`
	Attrs   struct {
		Note         string `json:"note"`
		NoteableType string `json:"noteable_type"`
		Action       string `json:"action"` // older GitLab leaves it out
		System       bool   `json:"system"`
	} `json:"object_attributes"`
	MR *struct {
		IID        int    `json:"iid"`
		State      string `json:"state"`
		LastCommit commit `json:"last_commit"`
	} `json:"merge_request"` // nil when the event names none
}

// decider returns the function that decides what a handled event asks for, or
// nil for an event Police doesn't read.
func decider(event string) func(body []byte) (verdict, error) {
	switch event {
	case mergeRequestHook:
		return mergeRequest
	case noteHook, confidentialNoteHook:
		return note
	}
	return nil
}

// logAction returns action if it is one GitLab documents, and "other" if not,
// since the value is request input.
func logAction(action string) string {
	switch action {
	case "", "open", "reopen", "update", "close", "merge", "approved", "approval", "unapproved", "unapproval", "create":
		return action
	}
	return "other"
}

// mergeRequest decides whether a Merge Request Hook asks for a review. Title,
// label and approval updates, close and merge don't.
func mergeRequest(body []byte) (verdict, error) {
	var e mrEvent
	if err := json.Unmarshal(body, &e); err != nil {
		return verdict{}, errNotEvent
	}
	a, d := e.Attrs, e.Changes.Draft
	v := verdict{action: logAction(a.Action)}
	switch {
	case a.State != "opened":
		v.ignore = "merge request not open"
	case a.Action == "open":
		v.job.Why = "opened"
	case a.Action == "reopen":
		v.job.Why = "reopened"
	case a.Action == "update" && a.OldRev != "":
		v.job.Why = "push"
	case a.Action == "update" && d != nil && d.Previous && !d.Current:
		v.job.Why = "ready"
		// A running review of this head skips the MR as a draft, and the queue
		// would drop an unforced job for that head as a redelivery.
		v.job.Force = true
	default:
		v.ignore = "not a review trigger"
	}
	if v.ignore != "" {
		return v, nil
	}
	err := v.target(e.Project.Path, a.IID, a.LastCommit.ID)
	return v, err
}

// note decides whether a Note Hook asks for a review: a new, human note on an
// open merge request with a line that is exactly the review command.
func note(body []byte) (verdict, error) {
	var e noteEvent
	if err := json.Unmarshal(body, &e); err != nil {
		return verdict{}, errNotEvent
	}
	a := e.Attrs
	v := verdict{action: logAction(a.Action)}
	switch {
	case a.NoteableType != "MergeRequest":
		v.ignore = "not a merge request note"
	case a.System:
		v.ignore = "system note"
	case strings.Contains(a.Note, fpMarker), strings.Contains(a.Note, summaryMarker):
		// Its text is partly the model's, so it must never trigger a review.
		v.ignore = "a Police note"
	case a.Action != "create" && a.Action != "":
		v.ignore = "not a new note"
	case !hasCommand(a.Note):
		v.ignore = "no review command"
	case e.MR == nil:
		return v, errNoMR
	case e.MR.State != "opened":
		v.ignore = "merge request not open"
	default:
		// The command reviews even a draft.
		v.job = queue.Job{Force: true, Why: "command"}
		err := v.target(e.Project.Path, e.MR.IID, e.MR.LastCommit.ID)
		return v, err
	}
	return v, nil
}

// target points v's job at a merge request. Only events that would queue a
// job are checked, so a malformed but ignored event still gets 200.
func (v *verdict) target(path string, iid int, head string) error {
	if path == "" || iid < 1 {
		return errNoMR
	}
	v.job.Ref = review.MRRef{Project: path, IID: iid}
	v.job.Head = head
	return nil
}

// hasCommand reports whether a line of the note outside fenced code is the
// review command, as GitLab ignores quick actions in code blocks.
func hasCommand(note string) bool {
	var fc byte // the open fence's character; 0 outside a fence
	var fn int  // the open fence's length
	for line := range strings.Lines(note) {
		t := strings.TrimSpace(line)
		c, n := fenceRun(t)
		if fc != 0 {
			// As in CommonMark, only a bare run of the same character, at least as long, closes it.
			if c == fc && n >= fn && n == len(t) {
				fc = 0
			}
			continue
		}
		switch {
		case n > 0 && (c == '~' || !strings.Contains(t[n:], "`")): // a later backtick makes it an inline code span
			fc, fn = c, n
		case t == reviewCommand:
			return true
		}
	}
	return false
}

// fenceRun returns the character and length of the run of three or more '`'
// or '~' that starts t, or 0 and 0 if t has none.
func fenceRun(t string) (byte, int) {
	if t == "" || (t[0] != '`' && t[0] != '~') {
		return 0, 0
	}
	n := 1
	for n < len(t) && t[n] == t[0] {
		n++
	}
	if n < 3 {
		return 0, 0
	}
	return t[0], n
}
