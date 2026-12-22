---
name: systematic-code-review
description: Review a code change systematically, pass by pass (correctness, errors, context and concurrency, compatibility, security, tests, conventions), keeping only evidence-backed findings ranked by severity and ending in APPROVED or CHANGES_REQUESTED. Use after implementation and before QA verification.
---

# Systematic code review

Review the change the plan asked for, against the plan's acceptance criteria. Report only problems you can show.

## 1. Establish the scope

Use read-only git commands only:
- `git status --short`
- `git diff` and `git diff --cached`
- `git diff <base>...HEAD`, when given a base

Untracked files are part of the change: read them in full.

Also read the plan and its acceptance criteria. Without them, review for correctness only, and say that you had no plan.

## 2. Understand before judging

- Read every changed file in full, not just the diff hunks.
- For every changed or new function, `Grep` its callers and its tests.
- Trace the main path end to end once, from input to output.

## 3. Get cheap evidence

Run `go build ./...`, `go vet ./...` and `go test ./...`. A failure here is a critical finding. Do not duplicate verifier's job beyond this.

## 4. Review in passes

Do the passes one at a time; looking for everything at once misses things.

**A. Correctness**
- Boundaries: off-by-one, empty input, one element, the maximum size.
- Nil and zero values, unchecked type assertions, map iteration order.
- Byte versus rune indexes in strings, and integer overflow.
- Loops that may never end, and conditions that are inverted.
- Does the code do what the acceptance criteria say, including the error paths?

**B. Error handling**
- Every error is checked. No `x, _ :=` or `_ =` without a stated reason.
- Errors are wrapped with `%w` and context, prefixed by the package name, as elsewhere in the code.
- Usage mistakes wrap `errUsage`, so they exit 2.
- Nothing outside `main` prints an error or calls `os.Exit`.
- Partial results still reach the output when a later step fails (`errors.Join`).

**C. Context, cancellation and concurrency**
- `ctx` is passed down, never stored in a struct, and checked in long loops.
- HTTP requests carry the context. Timers and tickers are stopped.
- Every goroutine can exit. Shared state is guarded.
- Signals (Ctrl-C, and SIGTERM in CI) lead to a clean, partial result.

**D. Compatibility**
- Flag names and defaults, environment variables, JSON field names and `omitempty`, text output and exit codes.
- Any change here must be in the plan. Otherwise it is a major finding.

**E. Security**
- Secrets never appear in flags, logs, error messages or output.
- Untrusted input (diffs, model replies, API responses) is size-limited, and control characters are cleaned before printing.
- HTTP calls have timeouts and body limits. Paths are never built from untrusted input without checks.

**F. Tests**
- Every acceptance criterion has a test, and error paths are tested.
- Tests use fakes, not a live model, and follow the table-driven style.
- Spot-check one test: would it fail if the code were wrong?

**G. Conventions and maintainability**
- Standard library only, and the code is gofmt clean.
- Names match the surrounding code. No duplicated or dead code.
- Comments are one or two lines and explain why.
- The README flags table and the usage text match the new behaviour.

## 5. Verify each finding

For every candidate finding:
1. Write a concrete failure scenario: this input, in this state, gives this wrong result.
2. Follow the code path end to end to confirm it.
3. If it is cheap, prove it with a command, or with a test in a temporary directory. Never write the test into the repository.

Drop any finding you cannot make concrete. A finding that is real but predates the change goes under "Pre-existing" and does not block.

## 6. Rank by severity

| Severity | Meaning |
|---|---|
| critical | Wrong results, lost findings, a security hole, a build or test failure, or an unplanned break in compatibility |
| major | A bug on a realistic path, a missing error check, an untested acceptance criterion, a convention break that will cause bugs |
| minor | An edge case that is unlikely but possible, unclear code, a missing doc update |
| nit | Wording, naming or style within the conventions |

## 7. Give a verdict

- **CHANGES_REQUESTED** if there is any critical or major finding.
- **APPROVED** otherwise. List the minor findings and nits anyway.

Do not report:
- Preferences that the project's conventions do not back.
- Speculation without a failure scenario.
- Anything the plan explicitly put out of scope.

## Report template

```markdown
## Verdict: APPROVED | CHANGES_REQUESTED

Scope: <files reviewed, diff base>. Plan: <given / not given>.
Evidence run: go build / vet / test: <pass or fail>

### Critical
1. path/file.go:123: <defect>.
   Scenario: <input → wrong result>. Fix: <one line>.

### Major
### Minor
### Nits
### Pre-existing (not blocking)
```
