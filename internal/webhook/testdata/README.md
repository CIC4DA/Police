# Webhook fixtures

Synthetic GitLab webhook bodies for the handler tests. They are modelled on the
payloads documented at <https://docs.gitlab.com/user/project/integrations/webhook_events/>
(merge request events and comment events), with invented projects, people and
commit SHAs. `mr-open.json` and `note-command.json` keep many of the extra fields
GitLab sends, such as `user`, `repository`, `labels` and `changes`, so the tests
show that decoding ignores them.

The tests change single fields of these files (an action, a state, a note's text)
to build each variation, so a fixture exists only for each documented shape.

| Fixture | Event | What it is |
| --- | --- | --- |
| `mr-open.json` | Merge Request Hook | `open` of group/shop!7 |
| `mr-push.json` | Merge Request Hook | `update` with `oldrev`: a push onto !7 |
| `mr-title-edit.json` | Merge Request Hook | `update` of !7's title, with no `oldrev` |
| `mr-ready.json` | Merge Request Hook | `update` of !9 with `changes.draft` true to false |
| `mr-draft.json` | Merge Request Hook | `update` of !9 with `changes.draft` false to true |
| `mr-close.json` | Merge Request Hook | `close` of !7 |
| `mr-merge.json` | Merge Request Hook | `merge` of !7 |
| `mr-approved.json` | Merge Request Hook | `approved` on !7 |
| `note-command.json` | Note Hook | a new `/police review` comment on !7 |
| `note-other.json` | Note Hook | a new ordinary comment on !7 |
| `note-issue.json` | Note Hook | `/police review` on issue #3 |
| `note-commit.json` | Note Hook | `/police review` on a commit |
