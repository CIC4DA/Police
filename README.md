# Police

Police reviews code changes with a language model that you run yourself. It reads a
unified diff, asks the model about each changed file, and prints the problems it finds
with the file and line they are on.

It is at phase 1: a command-line tool that works with any OpenAI-compatible API,
such as a local [Ollama](https://ollama.com). Posting comments on merge requests comes later.

## Quick start (CLI)

You need Go 1.26.5 or later and a model server. With Ollama:

```sh
ollama pull qwen2.5-coder:7b
```

Build Police:

```sh
git clone https://github.com/CIC4DA/Police.git
cd Police
go build -o police ./cmd/police
```

Tell it where the model is, then pipe it a diff:

```sh
export POLICE_MODEL_URL=http://localhost:11434/v1
export POLICE_MODEL=qwen2.5-coder:7b

git diff main | ./police review
```

Each finding is printed as `file:line: severity: title`, the shape compilers use, so
most editors can jump to it:

```
internal/store/store.go:48: high: Index out of range (bug, confidence 1)
    The loop runs while i <= n, so items[i] is read one past the end.
    Suggestion: Use i < n.

1 finding in 1 file: 1 high.
```

Useful flags (`./police review -h` lists them all):

| Flag | What it does |
|---|---|
| `--file x.diff` | Read the diff from a file instead of stdin |
| `--model-url`, `--model` | Override `POLICE_MODEL_URL` and `POLICE_MODEL` |
| `--format json` | Print JSON, for scripts |
| `--tests` | Also review test files, which are skipped by default |
| `--verbose` | Log each dropped or moved finding and the tokens each reply used |
| `--timeout 25m` | Stop after this long and print what was found so far; overrides `POLICE_TIMEOUT`, and `0` means no limit |

`POLICE_MODEL_API_KEY`, if set, is sent as a bearer token; a local Ollama doesn't need one.
`POLICE_TIMEOUT`, such as `25m`, limits how long a review runs when `--timeout` isn't
given. Unset or `0` means no limit, so one job can set `POLICE_TIMEOUT=0` or pass
`--timeout 0` to switch off a limit set for a whole GitLab group.
Police skips files it can't usefully review and says why: binary, deleted, lock,
vendored, minified, generated, test and very large files.

The exit code is 0 when the review ran (whatever it found), 1 when it failed, and 2
for a usage mistake. A timeout, Ctrl-C or SIGTERM stops a review, prints what was found
so far and exits with 1.

### What to expect

With qwen2.5-coder:7b, Police finds plain bugs such as an index past the end of a slice
or a dropped error, but misses subtler ones such as a data race, and some findings are
wrong. On a CPU, each file (or each part of a long file) takes 20–60 seconds; a GPU is
several times faster.
