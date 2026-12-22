---
name: planning
description: Analyze a requirement and turn it into an implementation plan with testable acceptance criteria, single-owner file assignments and a task breakdown for the specialist agents. Use before any change that touches more than one file or changes behaviour.
---

# Planning

A plan is finished when another agent could carry it out, and verifier could check it, without asking you a question.

## 1. Restate the requirement

- Write the goal in one or two sentences, describing what the user will see change.
- List what is in scope and what is explicitly out of scope.
- List every ambiguity:
  - If it changes the design, ask the user.
  - Otherwise, pick the conventional default and record it under Assumptions.

## 2. Gather evidence

- Read the code the change touches, and its callers: `Grep` for the function and type names.
- Find the existing pattern to follow and cite it as file:line. Extending a pattern beats inventing one.
- Check what already exists. A field, flag or helper may already do half the job: `Reviewer.ContextTokens` exists but has no flag, for example.
- Every fact needs a citation. Anything you cannot cite goes under Assumptions.

## 3. Write acceptance criteria

Write each criterion so that verifier can check it with a command, in the form: given *input*, when *command*, then *output, exit code and stderr*.

- Good: "Given a model that takes 5 s, `police review --timeout 1s` prints the findings so far, exits 1, and stderr mentions the deadline."
- Bad: "Timeouts work properly."

Every plan also includes these criteria:
- The new behaviour, including its error paths.
- Backward compatibility: default behaviour, text and JSON output, and exit codes 0, 1 and 2 are unchanged, unless the plan says otherwise.
- The check suite in CLAUDE.md passes.

## 4. Choose the design

- List two or three options only when there is a genuine choice, with one line of tradeoffs for each.
- Pick the simplest option that meets the criteria and fits the project's conventions (CLAUDE.md).
- Write new types, interfaces and function signatures without bodies.
- Mark every change to public behaviour: flags, environment variables, JSON fields, exit codes, output text.
- Standard library only. A new dependency needs the user's approval before the plan goes ahead.

## 5. Break the work into tasks

| Field | Content |
|---|---|
| id | T1, T2, ... |
| owner | implementer or test-engineer |
| files | exact paths |
| depends on | task ids, or none |
| parallel | yes or no |
| done when | the acceptance criteria it satisfies |

Rules:
- **One owner per file across the whole plan.** If two tasks need the same file, merge them or sequence them.
- Tests go to test-engineer. Tests can run in parallel with the implementation once the plan defines the interface.
- Keep each task reviewable in one sitting: roughly under 300 changed lines.
- Documentation (README flags table, usage text) is part of the task that changes the behaviour.

## 6. Plan the verification

- Map every acceptance criterion to a unit test, a CLI test with a fake model, or a verifier command.
- List three to five plausible mistakes for mutation-tester to plant: an ignored error, an off-by-one, a missing `errUsage` wrap, and so on.
- Say whether a live-model run is needed. Usually it is not, because it is slow.

## 7. List the risks

For each risk: what could go wrong, how we would notice, and what we would do about it.

## Scale

- **One file, no change in behaviour:** a short plan is enough (goal, criteria, the file).
- **Everything else:** use the full template.
- **A plan that changes public behaviour or adds a dependency:** show it to the user before assigning tasks.

## Template

```markdown
# Plan: <title>

## Goal
<one or two sentences>

## Scope
- In: ...
- Out: ...

## Assumptions
- ...

## Evidence
- <fact> (path/file.go:123)

## Acceptance criteria
1. Given ..., when `...`, then ... (exit N).
2. Backward compatibility: ...
3. The check suite passes.

## Design
<chosen option and why; signatures; public-behaviour changes>

## Tasks
| id | owner | files | depends on | parallel | done when |
|---|---|---|---|---|---|

## Verification
| criterion | test or command |
|---|---|
Mutations to plant: ...

## Risks
- ...
```
