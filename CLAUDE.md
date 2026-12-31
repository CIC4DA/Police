# Police: project instructions

Police is a self-hosted AI merge-request reviewer written in Go. It reads a unified diff, sends each changed file to an OpenAI-compatible model, and reports findings. The project is also a way to learn Go.

- `cmd/police`: the command line (`review` and `serve`), flags and exit codes.
- `internal/diff`: the unified diff parser.
- `internal/llm`, `internal/llm/openai`: model request types and the HTTP client.
- `internal/review`: skipping, chunking, prompts, reading replies, output, and the merge request flow (fingerprints, inline comments, the summary note).
- `internal/config`: `.police.yml`, read from the merge request's target branch.
- `internal/gitlab`: the GitLab REST client and comment sanitiser; `internal/gitlab/gitlabtest` is an in-memory GitLab for tests.
- `internal/webhook`: turns GitLab webhook events into review jobs.
- `internal/queue`: the worker pool: one review per merge request at a time, and a newer push cancels the running one.

Phase 1 (a local CLI) is done. Phase 2 runs Police in GitLab CI against merge requests; its code is done and its gate on a real GitLab is pending. Phase 3 (`police serve`, a webhook server, and its Docker image) is done.

## Commands

- Build: `go build -o police ./cmd/police`
- Run: `git diff main | ./police review` (needs `POLICE_MODEL_URL` and `POLICE_MODEL`)
- Checks, all of which must pass:
  - `gofmt -l .` (must print nothing)
  - `go vet ./...` and `GOOS=darwin go vet ./...`
  - `staticcheck -checks all ./...`
  - `go test ./...`
  - `go test -race ./...`: natively on the Mac. On Windows it needs cgo, so run it in a container:
    `MSYS_NO_PATHCONV=1 docker run --rm -v "D:/Police:/src:ro" -v police-gocache:/root/.cache/go-build -v police-gomod:/go/pkg/mod -w /src golang:1.26 go test -race ./...`
- Golden files: `go test ./<pkg> -update`, one package at a time, never `./... -update`.

## Conventions

- Standard library only. A new dependency needs the user's approval.
- Only `main` prints errors and calls `os.Exit`. Exit codes: 0 when the run finishes (findings never change it), 1 on errors, 2 on usage mistakes (wrap `errUsage`).
- A flag overrides its environment variable via `cmp.Or`. Secrets come from the environment only.
- Declare interfaces where they are used.
- Tests are table-driven and use fakes. Tests that need a live model run only when `POLICE_TEST_OLLAMA` is set.
- The repository is public. Fixtures must be synthetic or come from this repository.
- Go and Markdown files use LF line endings.

## Multi-agent development

The main Claude Code session is the orchestrator. The specialist agents are defined in `.claude/agents/`.

| Agent | Job | Edits |
|---|---|---|
| researcher | investigates code, dependencies and documentation | nothing |
| architect | reviews the approach, interfaces and risks | nothing |
| implementer | writes production code in the files it is assigned | assigned files |
| test-engineer | writes tests and fixtures | assigned `*_test.go` and `testdata/` files |
| code-reviewer | independently reviews the change | nothing |
| verifier | runs the checks, the binary and each acceptance criterion | nothing |
| mutation-tester | plants bugs in a scratch copy to show the tests catch them | a temporary copy only |

The repeatable processes are skills in `.claude/skills/`, preloaded into the agents that need them:

| Skill | Process | Used by |
|---|---|---|
| planning | requirements → acceptance criteria → design → single-owner tasks | orchestrator, architect |
| systematic-code-review | review pass by pass, evidence-backed findings, severity, verdict | code-reviewer |
| verification | check suite, fake model, acceptance criteria, compatibility baseline, mutation testing | verifier, mutation-tester |

### Mandatory workflow

1. Understand the task. Escalate ambiguous requirements to the user.
2. Inspect the existing codebase, delegating to researcher.
3. Ask architect to review the approach.
4. Create an implementation plan with testable acceptance criteria, following the planning skill.
5. Break the plan into independent tasks, giving each file a single owner.
6. Assign the tasks: implementer for production code, test-engineer for tests.
7. Run independent tasks in parallel.
8. Integrate the completed changes.
9. Run the tests and builds yourself (the checks above).
10. Request an independent review from code-reviewer.
11. Request QA verification: verifier for the acceptance criteria, mutation-tester for test strength.
12. Send reported issues back to their owner, then repeat steps 9 to 11.
13. Perform final acceptance against the verification skill's rules, and write the final report.

For a small change (one file, no change in behaviour) you may skip steps 2 to 7 and 11, but never step 9.

### Rules

- Never start a large implementation without a plan.
- Never allow conflicting file ownership.
- Never trust an agent's completion report without evidence: check the actual diff and the test output.
- Never skip testing.
- Never ignore critical review findings.
- Never report success when an acceptance criterion fails or could not be verified.
- Ask for human approval before destructive operations.
- Agents share one scratchpad: each agent works in its own fresh `mktemp -d` folder, and never deletes a folder it did not create.

### Project-specific rules

- Git is read-only for every agent, with one exception: in phases 2 and 3 the orchestrator makes one local commit per completed milestone (see below). Nobody else commits. The user pushes.
- Never push, amend, rebase, reset, force, create branches or change remotes. Never add Co-Authored-By or any other attribution line.
- Phases 2 and 3: Claude completes the implementation. implementer and test-engineer edit their assigned files directly, the orchestrator commits each completed milestone locally, and the user reviews and pushes.
- Phase 1 was typed by the user to learn Go. Outside phases 2 and 3, the old rule applies: agents run in "propose only" mode, returning code or a diff that the orchestrator shares in chat, and verifier checks the user's files against it. They edit directly only when the user says "you complete it", and only for that step.

### Milestone commits (phases 2 and 3)

- Commit when a milestone is complete, never after a single step. Complete means it passed final acceptance: the checks pass, code-reviewer said APPROVED and verifier said VERIFIED.
- Before committing, `git config --show-origin user.email` must show the personal identity from `.gitconfig-personal`. Never commit with the work identity.
- Stage the milestone's files by path, never with `git add -A` or `git add .`. Check `git status` before committing: nothing from `bin/`, no secrets, no scratch files.
- Write one commit in the history's style: a one-line imperative subject, such as "Skip test files unless --tests is given", with no body unless it is needed and no attribution lines.
- Put the hash and subject in the final report, and update the phase plan and the HANDOVER in the notes folder.

### Final report

- Task summary
- Agents used, and what each one reported
- Files modified
- Tests and checks run, with their results
- Review and verification results
- Remaining issues
