---
name: verification
description: Verify a change by running it. Runs the check suite, builds the binary, runs it against a fake model and checks each acceptance criterion and the backward-compatibility baseline, with evidence; also compares files against reference code and runs mutation testing. Use for QA verification and final acceptance.
---

# Verification

Trust only what you ran. Every verdict needs the command, its exit code and the relevant output.

All commands below are for Git Bash, run from the repository root. Never write into the repository: build, scratch files and fake servers go in a temporary directory.

## 1. Collect the inputs

- The acceptance criteria from the plan. If they are missing or vague, report that; never make criteria up.
- The change itself (`git status --short`, `git diff`).
- Reference code, if the orchestrator gave you some (see section 6).

## 2. Run the check suite

```bash
gofmt -l .                       # must print nothing
go vet ./... && GOOS=darwin go vet ./...
staticcheck -checks all ./...
go test ./...
# Race detector: natively on the Mac; on Windows use the container command in CLAUDE.md
go test -race ./...
# Go and Markdown files must have no CR:
git ls-files -mo --exclude-standard -- '*.go' '*.md' | while read -r f; do
  n=$(tr -cd '\r' < "$f" | wc -c); [ "$n" -eq 0 ] || echo "$f: $n CR"; done
```

Record each command as PASS or FAIL, with the last lines of output for any failure.

## 3. Build the binary and the fake model

```bash
tmp=$(mktemp -d)
go build -o "$tmp/police$(go env GOEXE)" ./cmd/police
go build -o "$tmp/fake-model$(go env GOEXE)" .claude/skills/verification/fake-model.go
```

[fake-model.go](fake-model.go) serves an OpenAI-compatible chat API with a canned reply. It prints its base URL on its first line. Its flags:

| Flag | Default | Use |
|---|---|---|
| `-reply file` | `{"findings": []}` | the model's reply text |
| `-status N` | 200 | answer with an error status, such as 500 for retries |
| `-delay d` | 0 | answer slowly, for timeouts and cancellation |

Start it, read its URL, and stop it by its process ID:

```bash
"$tmp/fake-model" -reply "$tmp/reply.json" > "$tmp/url" 2> "$tmp/fake.log" & FPID=$!
for i in $(seq 50); do [ -s "$tmp/url" ] && break; sleep 0.1; done
export POLICE_MODEL_URL=$(head -1 "$tmp/url") POLICE_MODEL=m
# ... run police ...
kill $FPID; wait $FPID 2>/dev/null
```

- Run the built binary, never `go run`: on Windows, `go run` leaves the server running after `kill`.
- `fake.log` counts the requests, which shows the retries. It also logs "the client gave up" when police cancels a request.
- An unreachable model is `POLICE_MODEL_URL=http://127.0.0.1:1/v1`.

A diff and a reply that give one finding:

```bash
cat > "$tmp/calc.diff" <<'EOF'
diff --git a/calc.go b/calc.go
new file mode 100644
index 0000000..1111111
--- /dev/null
+++ b/calc.go
@@ -0,0 +1,5 @@
+package calc
+
+func Div(a, b int) int {
+	return a / b
+}
EOF
echo '{"findings": [{"line": 4, "code": "return a / b", "severity": "high", "category": "bug", "title": "Division by zero", "explanation": "b may be 0.", "confidence": 0.9}]}' > "$tmp/reply.json"
```

## 4. Check each acceptance criterion

For each criterion:
1. Design the command that would show it failing, not just the one that shows it passing.
2. Run it, keeping stdout, stderr and the exit code apart:
   ```bash
   "$tmp/police" review --file "$tmp/calc.diff" > "$tmp/out" 2> "$tmp/err"; echo "exit=$?"
   ```
3. Compare the output with the criterion, and give a verdict:
   - **PASS:** the observed result matches the criterion.
   - **FAIL:** it does not. Quote the difference.
   - **UNVERIFIED:** you could not test it. Say why. This never counts as a pass.

## 5. Check backward compatibility

These were all observed at 36e1873, the end of phase 1. Re-run them unless the plan changes one on purpose.

| Case | Command | Expected |
|---|---|---|
| no command | `police` | exit 2, usage on stderr |
| help | `police review -h` | exit 0 |
| bad format | `police review --format xml` | exit 2, "--format must be text or json" |
| no model | `police review` with no model set | exit 2, "no model: set --model-url and --model" |
| empty diff | `: \| police review` | exit 0, warning "the diff is empty", "No findings." |
| no findings | fake model, default reply | exit 0, "No findings." |
| one finding, text | fake model, the reply above | exit 0, `calc.go:4: high: Division by zero (bug, confidence 0.9)`, summary "1 finding in 1 file: 1 high." |
| one finding, JSON | the same with `--format json` | exit 0, `{"findings": [...], "skipped": []}` |
| server error | `-status 500` | exit 1 after 3 requests in about 3 s, the error names the status |
| unreachable | `http://127.0.0.1:1/v1` | exit 1, "No findings." then a connection error |

## 6. Compare against reference code ("check my files")

When the orchestrator gives you reference files:

```bash
diff -u "<reference>" "<working file>"
```

Report every difference, however small: code, comments, whitespace, line endings. A difference may be intended, but the user decides that, not you.

## 7. Mutation testing

Mutation testing checks that the tests catch bugs, not just that they pass.

```bash
copy=$(mktemp -d)
tar --exclude=./.git --exclude=./bin -cf - . | (cd "$copy" && tar -xf -)
(cd "$copy" && go test ./...)    # must pass before any mutation
```

Then, for each mutation:
1. Plant one plausible bug in the changed code, in the copy only.
2. Run that package's tests: `(cd "$copy" && go test ./internal/review/)`.
3. Record CAUGHT (and by which test) or SURVIVED.
4. Restore the file from the repository before the next mutation.

Plant 5 to 10 mutations. Good candidates:
- an ignored error, or a flipped comparison
- an off-by-one, or a dropped guard
- a missing `errUsage` wrap, or a flag that stops overriding its environment variable
- a dropped `ctx`, or partial findings lost on the error path

At the end, run the tests in the copy once more to confirm they pass, then `rm -rf "$copy"`.

## 8. Final acceptance

- **VERIFIED:** every check passes and every criterion is PASS.
- **FAILED:** any check fails or any criterion is FAIL.
- Any UNVERIFIED criterion means the change is not verified. Say what is needed to test it.
- Never report success while a criterion fails.

Clean up: stop every fake server you started (`kill $FPID`), then `rm -rf "$tmp"`.

## Report template

```markdown
## Result: VERIFIED | FAILED

### Check suite
| command | result |
|---|---|

### Acceptance criteria
| # | criterion | verdict | evidence (command → exit, key output) |
|---|---|---|---|

### Backward compatibility
<all as expected, or the rows that differ>

### Reference differences   (if reference code was given)
### Mutation testing        (if run): N of M caught
| file:line | mutation | caught by / SURVIVED |
|---|---|---|

### Surprises
```
