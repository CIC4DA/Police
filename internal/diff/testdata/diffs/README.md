# Diff fixtures

Real `git diff` output for the parser tests. Each file is exactly what git
printed (default settings, `core.quotepath` on), except `empty-context-line.diff`,
noted below. Don't open these in an editor that trims whitespace or rewrites
line endings: several tests depend on the exact bytes.

| Fixture | What it covers |
| --- | --- |
| `multi-file-multi-hunk.diff` | 2 files, 3 hunks |
| `mixed.diff` | 15 files of every kind below, back to back |
| `new-file.diff` | `--- /dev/null`, `@@ -0,0 +1,2 @@` |
| `deleted-file.diff` | `+++ /dev/null`, `@@ -1 +0,0 @@` |
| `rename-pure.diff` | `rename from`/`rename to`; no `---`/`+++`, no hunks |
| `rename-edit.diff` | a rename plus a hunk |
| `mode-only.diff` | `old mode`/`new mode`; no `---`/`+++`, no hunks |
| `binary.diff` | `Binary files ... differ`; no hunks |
| `no-newline-eof.diff` | `\ No newline at end of file` |
| `crlf.diff` | hunk lines end in `\r\n` (the `@@` line doesn't) |
| `removed-double-dash.diff` | the removed line `-- note` shows as `--- note` |
| `quoted-path.diff` | `"a/caf\303\251.go"`: the quotes include the `a/` |
| `space-in-path.diff` | `--- a/my file.txt` ends in a tab |
| `one-line-ranges.diff` | `@@ -1 +1 @@` |
| `long-line.diff` | a 70,001-byte line |
| `empty-context-line.diff` | made by hand: a real diff with its `" "` context line trimmed to `""`, as a whitespace-trimming editor would |
| `merge-combined.diff` | `diff --cc` with `@@@` headers (`Parse` should reject it) |
| `police-1.0-cli-skeleton.diff` | this repo, `e49b38e..83ae092` |
| `police-1.1-core-types.diff` | this repo, `83ae092..89721b8` |
| `xcrypto-v0.57.0-v0.58.0.diff` | golang.org/x/crypto v0.57.0 → v0.58.0: 4,635 lines, 43 files, 103 hunks |

`xcrypto-v0.57.0-v0.58.0.diff` contains code from golang.org/x/crypto,
Copyright The Go Authors, under the BSD 3-Clause license in `xcrypto.LICENSE`.

Each `x.diff` except `merge-combined.diff` has an `x.golden.json`: what `Parse`
returns for it, as JSON. `go test ./internal/diff -update` rewrites them; read
the change with `git diff` before committing it.
