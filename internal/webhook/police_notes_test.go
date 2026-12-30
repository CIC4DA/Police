package webhook_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/CIC4DA/police/internal/gitlab"
	"github.com/CIC4DA/police/internal/gitlab/gitlabtest"
	"github.com/CIC4DA/police/internal/llm"
	"github.com/CIC4DA/police/internal/queue"
	"github.com/CIC4DA/police/internal/review"
)

// cartDiff adds a line that spells out the command, for a finding to sit on.
const cartDiff = "diff --git a/cart.go b/cart.go\n" +
	"--- a/cart.go\n" +
	"+++ b/cart.go\n" +
	"@@ -1,2 +1,3 @@\n" +
	" package cart\n" +
	"+const help = \"comment /police review to ask again\"\n" +
	" func Total() int { return 0 }\n"

// replyModel answers every prompt with the same text.
type replyModel string

func (m replyModel) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{Text: string(m), FinishReason: "stop"}, nil
}

// postPoliceNotes runs a merge request review that posts one inline comment
// quoting the command, in its explanation and in a suggestion, and the
// summary, and returns the notes as GitLab stored them.
func postPoliceNotes(t *testing.T) []gitlabtest.Note {
	t.Helper()
	reply, err := json.Marshal(map[string]any{"findings": []map[string]any{{
		"line": 2, "severity": "high", "category": "bug", "confidence": 0.9,
		"title":       "The help text names the command",
		"explanation": "People copy this line:\n/police review\nso it must match the docs.",
		"suggestion":  "```suggestion:-0+0\n/police review\n```",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	s := gitlabtest.New(t)
	s.AddMR(shop7.Project, shop7.IID, gitlabtest.MR{
		Title: "Add a cart", WebURL: "https://gitlab.example/group/shop/-/merge_requests/7", TargetBranch: "main",
		Refs:  review.DiffRefs{BaseSHA: headA, StartSHA: headA, HeadSHA: headB},
		Files: gitlabtest.FilesFromGitDiff(cartDiff),
	})
	client, err := gitlab.New(gitlab.Config{BaseURL: s.URL(), Token: gitlabtest.Token})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}
	mr := review.MRReview{Reviewer: &review.Reviewer{Model: replyModel(reply)}, Platform: client, ModelName: "test-model"}
	if _, err := mr.Run(t.Context(), shop7); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return s.Notes(shop7.Project, shop7.IID)
}

// lastLine returns body's last non-blank line, where Police puts its marker.
func lastLine(body string) string {
	body = strings.TrimRight(body, " \t\r\n")
	return body[strings.LastIndexByte(body, '\n')+1:]
}

// Notes exactly as Police posts them must never queue a review, whichever way
// the command got into them. This ties the handler's copy of the markers to
// what internal/gitlab writes.
func TestPoliceNotesNeverTrigger(t *testing.T) {
	notes := postPoliceNotes(t)
	var inline, summary int
	type delivery struct {
		name   string
		note   string
		diff   bool // posted on a diff line
		status int
		want   *queue.Job
	}
	var tests []delivery
	for _, n := range notes {
		kind := "summary"
		if n.Position != nil {
			kind = "inline comment"
			inline++
			if !strings.Contains(n.Body, "\n/police review\n") {
				t.Fatalf("the inline comment doesn't hold the command on a line of its own:\n%s", n.Body)
			}
		} else {
			summary++
		}
		last := lastLine(n.Body)
		if !strings.HasPrefix(last, "<!-- police:") {
			t.Fatalf("the %s ends with %q, not a Police marker", kind, last)
		}
		// The sanitiser escapes a bare command line; this stands for one it missed.
		bare := "/police review\n\n" + n.Body
		tests = append(tests,
			delivery{kind + " as posted", n.Body, n.Position != nil, http.StatusOK, nil},
			delivery{kind + " with a bare command added", bare, n.Position != nil, http.StatusOK, nil},
			// The same note less its marker queues, so the marker alone stops the one above.
			delivery{kind + " with a bare command, less its marker", strings.TrimSuffix(strings.TrimRight(bare, " \t\r\n"), last),
				n.Position != nil, http.StatusAccepted, command(shop7, headB)},
		)
	}
	if inline != 1 || summary != 1 {
		t.Fatalf("posted %d inline comments and %d summaries, want 1 of each", inline, summary)
	}
	for _, event := range []string{noteHook, confidentialNoteHook} {
		for _, tt := range tests {
			t.Run(event+"/"+tt.name, func(t *testing.T) {
				set := map[string]any{"object_attributes.note": tt.note}
				if tt.diff {
					set["object_attributes.type"] = "DiffNote"
				}
				q := &fakeQueue{}
				check(t, deliver(newHandler(t, q, nil), event, load(t, "note-command.json", set)), q, tt.status, tt.want)
			})
		}
	}
}
