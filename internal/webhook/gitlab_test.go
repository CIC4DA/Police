package webhook_test

import (
	"net/http"
	"testing"

	"github.com/CIC4DA/police/internal/queue"
)

func TestMergeRequestHook(t *testing.T) {
	fx := func(name string, set map[string]any) []byte { return load(t, name, set) }
	attrs := func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			m["object_attributes."+kv[i].(string)] = kv[i+1]
		}
		return m
	}
	const (
		queued  = http.StatusAccepted
		ignored = http.StatusOK
		bad     = http.StatusBadRequest
	)
	runHooks(t, mrHook, []hookCase{
		{"open", fx("mr-open.json", nil), queued, job(shop7, headA, "opened")},
		{"reopen", fx("mr-open.json", attrs("action", "reopen")), queued, job(shop7, headA, "reopened")},
		{"push", fx("mr-push.json", nil), queued, job(shop7, headB, "push")},
		// Force, so a running review that skipped the same head as a draft can't absorb it.
		{"marked ready", fx("mr-ready.json", nil), queued, &queue.Job{Ref: shop9, Head: headC, Force: true, Why: "ready"}},
		// New code is what needs the review, so a push names the job.
		{"push that also marks ready", fx("mr-ready.json", attrs("oldrev", headA)), queued, job(shop9, headC, "push")},
		// Drafts are left to .police.yml, so these are queued without Force.
		{"opened as a draft", fx("mr-open.json", attrs("draft", true, "work_in_progress", true, "title", "Draft: Add a cart")),
			queued, job(shop7, headA, "opened")},
		{"push to a draft", fx("mr-push.json", attrs("draft", true, "work_in_progress", true)), queued, job(shop7, headB, "push")},
		{"project in a subgroup", fx("mr-open.json", map[string]any{"project.path_with_namespace": "group/sub/shop"}),
			queued, job(subShop7, headA, "opened")},
		{"no last commit", fx("mr-open.json", attrs("last_commit", removed{})), queued, job(shop7, "", "opened")},

		// Updates that bring no new code.
		{"title edit", fx("mr-title-edit.json", nil), ignored, nil},
		// Only an event that would queue names a merge request, so only it is checked.
		{"title edit with no project", fx("mr-title-edit.json", map[string]any{"project": removed{}}), ignored, nil},
		{"update with an empty oldrev", fx("mr-push.json", attrs("oldrev", "")), ignored, nil},
		{"update with a null oldrev", fx("mr-push.json", attrs("oldrev", nil)), ignored, nil},
		{"marked draft", fx("mr-draft.json", nil), ignored, nil},
		{"draft change with no previous value", fx("mr-ready.json", map[string]any{"changes.draft": map[string]any{"current": false}}),
			ignored, nil},

		{"close", fx("mr-close.json", nil), ignored, nil},
		{"merge", fx("mr-merge.json", nil), ignored, nil},
		{"approved", fx("mr-approved.json", nil), ignored, nil},
		{"approval", fx("mr-approved.json", attrs("action", "approval")), ignored, nil},
		{"unapproved", fx("mr-approved.json", attrs("action", "unapproved")), ignored, nil},
		{"unapproval", fx("mr-approved.json", attrs("action", "unapproval")), ignored, nil},
		{"an action GitLab may add later", fx("mr-open.json", attrs("action", "archive")), ignored, nil},
		{"no action", fx("mr-open.json", attrs("action", removed{})), ignored, nil},

		// Each trigger, on a merge request that isn't open.
		{"open of a closed merge request", fx("mr-open.json", attrs("state", "closed")), ignored, nil},
		{"reopen of a locked merge request", fx("mr-open.json", attrs("action", "reopen", "state", "locked")), ignored, nil},
		{"push to a merged merge request", fx("mr-push.json", attrs("state", "merged")), ignored, nil},
		{"ready on a closed merge request", fx("mr-ready.json", attrs("state", "closed")), ignored, nil},
		{"open with no state", fx("mr-open.json", attrs("state", removed{})), ignored, nil},

		// Bodies that aren't a usable event.
		{"not JSON", []byte("this is not JSON"), bad, nil},
		{"empty body", []byte{}, bad, nil},
		{"truncated", fx("mr-open.json", nil)[:200], bad, nil},
		{"data after the event", append(fx("mr-open.json", nil), "{}"...), bad, nil},
		{"a JSON array", []byte(`[{"object_kind":"merge_request"}]`), bad, nil},
		{"iid as a string", fx("mr-open.json", attrs("iid", "7")), bad, nil},
		{"no project path", fx("mr-open.json", map[string]any{"project.path_with_namespace": removed{}}), bad, nil},
		{"empty project path", fx("mr-open.json", map[string]any{"project.path_with_namespace": ""}), bad, nil},
		{"no project", fx("mr-open.json", map[string]any{"project": removed{}}), bad, nil},
		{"no iid", fx("mr-open.json", attrs("iid", removed{})), bad, nil},
		{"iid 0", fx("mr-open.json", attrs("iid", 0)), bad, nil},
		{"negative iid", fx("mr-open.json", attrs("iid", -3)), bad, nil},
	})
}

func TestNoteHook(t *testing.T) {
	fx := func(name string, set map[string]any) []byte { return load(t, name, set) }
	cmd := func(set map[string]any) []byte { return fx("note-command.json", set) }
	says := func(note string) []byte { return cmd(map[string]any{"object_attributes.note": note}) }
	const (
		queued  = http.StatusAccepted
		ignored = http.StatusOK
		bad     = http.StatusBadRequest
	)
	want := command(shop7, headB)
	// policeComment is an inline comment shaped as Police posts it: the sanitiser
	// leaves code alone, so a suggestion can hold the command.
	const policeComment = "**Low** · docs: The README omits how to ask again\n\n" +
		"People can't find the command.\n\n" +
		"**Suggestion:**\n```suggestion:-0+0\n/police review\n```\n\n" +
		"<sub>Police · confidence 0.8</sub>\n\n<!-- police:fp:0123456789abcdef -->"
	tests := []hookCase{
		{"command", cmd(nil), queued, want},
		{"command with no action, as older GitLab sends", cmd(map[string]any{"object_attributes.action": removed{}}), queued, want},
		{"command padded with spaces", says("  /police review  "), queued, want},
		{"command padded with a tab and CRLF", says("\t/police review\r\n"), queued, want},
		{"command on a line of its own", says("Thanks, the total looks right now.\n\n/police review\nThe tests pass."), queued, want},
		{"command on a line of its own, CRLF", says("Thanks.\r\n/police review\r\nBye."), queued, want},
		{"command on the last line", says("Pushed a fix.\n/police review"), queued, want},
		// The command reviews even a draft.
		{"command on a draft", cmd(map[string]any{
			"merge_request.draft": true, "merge_request.work_in_progress": true, "merge_request.title": "Draft: Add a cart"}),
			queued, want},
		{"command on a diff line", cmd(map[string]any{
			"object_attributes.type":     "DiffNote",
			"object_attributes.position": map[string]any{"new_path": "cart.go", "new_line": 12, "position_type": "text"}}),
			queued, want},
		{"project in a subgroup", cmd(map[string]any{"project.path_with_namespace": "group/sub/shop"}), queued, command(subShop7, headB)},
		{"no last commit", cmd(map[string]any{"merge_request.last_commit": removed{}}), queued, command(shop7, "")},

		// Text that isn't the command.
		{"other text", fx("note-other.json", nil), ignored, nil},
		// Without the command nothing needs the merge request, so its absence is no error.
		{"other text with no merge request", fx("note-other.json", map[string]any{"merge_request": removed{}}), ignored, nil},
		{"command with a suffix", says("/police reviewed"), ignored, nil},
		{"command mid-sentence", says("please /police review"), ignored, nil},
		{"command with an argument", says("/police review now"), ignored, nil},
		{"command without its verb", says("/police"), ignored, nil},
		{"command in another case", says("/Police Review"), ignored, nil},
		{"command with two spaces", says("/police  review"), ignored, nil},
		{"command in backticks", says("`/police review`"), ignored, nil},
		{"command quoted", says("> /police review"), ignored, nil},
		{"empty note", says(""), ignored, nil},
		{"no note", cmd(map[string]any{"object_attributes.note": removed{}}), ignored, nil},

		// Notes that may not trigger, even with the command.
		{"edited note", cmd(map[string]any{"object_attributes.action": "update"}), ignored, nil},
		{"an action GitLab may add later", cmd(map[string]any{"object_attributes.action": "archive"}), ignored, nil},
		{"system note", cmd(map[string]any{"object_attributes.system": true}), ignored, nil},
		{"note on an issue", fx("note-issue.json", nil), ignored, nil},
		{"note on a commit", fx("note-commit.json", nil), ignored, nil},
		{"note on a snippet", cmd(map[string]any{
			"object_attributes.noteable_type": "Snippet", "merge_request": removed{},
			"snippet": map[string]any{"id": 5, "title": "Cart notes"}}), ignored, nil},
		{"issue note that carries a merge request", cmd(map[string]any{"object_attributes.noteable_type": "Issue"}), ignored, nil},
		{"closed merge request", cmd(map[string]any{"merge_request.state": "closed"}), ignored, nil},
		{"merged merge request", cmd(map[string]any{"merge_request.state": "merged"}), ignored, nil},
		{"locked merge request", cmd(map[string]any{"merge_request.state": "locked"}), ignored, nil},

		// Bodies that aren't a usable event.
		{"not JSON", []byte("/police review"), bad, nil},
		{"truncated", cmd(nil)[:300], bad, nil},
		{"system as a string", cmd(map[string]any{"object_attributes.system": "false"}), bad, nil},

		// Police's own notes hold model text, so they never trigger.
		{"Police comment with the command in a suggestion", says(policeComment), ignored, nil},
		{"Police comment with the command on a bare line", says("**Low** · docs: Spelled out\n\n/police review\n\n" +
			"<sub>Police · confidence 0.8</sub>\n\n<!-- police:fp:0123456789abcdef -->"), ignored, nil},
		{"Police summary with the command on a bare line", says("### Police review\n\n/police review\n\n<!-- police:summary -->"),
			ignored, nil},
		{"fingerprint marker before the command", says("<!-- police:fp:0123456789abcdef -->\n/police review"), ignored, nil},

		// GitLab ignores quick actions in fenced code.
		{"command only in a backtick fence", says("To ask again, type:\n```\n/police review\n```"), ignored, nil},
		{"command only in a tilde fence", says("To ask again, type:\n~~~\n/police review\n~~~"), ignored, nil},
		{"command only in a fence with an info string", says("```text\n/police review\n```"), ignored, nil},
		{"command in a fence left open", says("Like this:\n```\n/police review"), ignored, nil},
		{"command after a closed backtick fence", says("```\n/police review\n```\n/police review"), queued, want},
		{"command after a closed tilde fence", says("~~~\ngo test ./...\n~~~\n/police review"), queued, want},
		{"command before a fence", says("/police review\n```\ngo test ./...\n```"), queued, want},
		// As in CommonMark, a fence closes only with a run of its own character,
		// at least as long, and a run with a later backtick is a code span.
		{"backtick fence holding a tilde line", says("```\n~~~\n/police review\n```"), ignored, nil},
		{"tilde fence holding a backtick line", says("~~~\n```\n/police review\n~~~"), ignored, nil},
		{"four-backtick fence holding a three-backtick line", says("````\n```\n/police review\n````"), ignored, nil},
		{"four-backtick fence after a shorter closer", says("````\n/police review\n```\n````"), ignored, nil},
		{"command after an inline code span", says("```go fmt``` tidied it\n/police review"), queued, want},
		{"command after a longer closer", says("```\n/police review\n````\n/police review"), queued, want},
		{"fence after a closer with text after it", says("```\n```go\n/police review"), ignored, nil},
		{"tilde fence whose info string holds a backtick", says("~~~ `x`\n/police review\n~~~"), ignored, nil},
		{"command after two-backtick lines", says("``\nx\n``\n/police review"), queued, want},
		{"command after an unpaired two-backtick line", says("``\n/police review"), queued, want},
	}
	// Internal notes, and notes on confidential issues, come as Confidential
	// Note Hook, and are judged the same way.
	for _, event := range []string{noteHook, confidentialNoteHook} {
		t.Run(event, func(t *testing.T) { runHooks(t, event, tests) })
	}
}

// A command note that names no merge request is malformed: it is refused, not
// ignored, and never queued.
func TestCommandNamingNoMergeRequest(t *testing.T) {
	tests := []struct {
		name string
		set  map[string]any
	}{
		{"no merge request", map[string]any{"merge_request": removed{}}},
		{"null merge request", map[string]any{"merge_request": nil}},
		{"no iid", map[string]any{"merge_request.iid": removed{}}},
		{"iid 0", map[string]any{"merge_request.iid": 0}},
		{"no project path", map[string]any{"project.path_with_namespace": removed{}}},
		{"no project", map[string]any{"project": removed{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue{}
			check(t, deliver(newHandler(t, q, nil), noteHook, load(t, "note-command.json", tt.set)), q, http.StatusBadRequest, nil)
		})
	}
}
