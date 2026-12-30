# Police

Police reviews code changes with a language model that you run yourself. It reads a
unified diff, asks the model about each changed file, and prints the problems it finds
with the file and line they are on.

It is a command-line tool that works with any OpenAI-compatible API, such as a local
[Ollama](https://ollama.com). In GitLab CI, it also posts its findings on merge requests.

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
| `--mr group/project!42` | Review a GitLab merge request and post the findings on it; see [Running in GitLab CI](#running-in-gitlab-ci) |
| `--model-url`, `--model` | Override `POLICE_MODEL_URL` and `POLICE_MODEL` |
| `--format json` | Print JSON, for scripts |
| `--tests` | Also review test files, which are skipped by default |
| `--verbose` | Log each dropped or moved finding and the tokens each reply used |
| `--timeout 25m` | Stop after this long and print what was found so far; overrides `POLICE_TIMEOUT`, and `0` means no limit |

`POLICE_MODEL_API_KEY`, if set, is sent as a bearer token; a local Ollama doesn't need one.
`POLICE_TIMEOUT`, such as `25m`, limits how long a review runs when `--timeout` isn't
given. Unset or `0` means no limit. A limit set as a GitLab group or project variable
wins over a job's own `variables:`, so a job switches it off with `--timeout 0`.
`POLICE_CA_BUNDLE`, if set, names a PEM file of extra CA certificates, trusted as well as
the system's, for a GitLab or model endpoint behind a private CA. `HTTP_PROXY`,
`HTTPS_PROXY` and `NO_PROXY` are honoured.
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

## Running in GitLab CI

A CI job can review every merge request of a GitLab project: `police review --mr` reads
the merge request through GitLab's API, reviews it, and posts what it finds on it.

Include the job template in the project's `.gitlab-ci.yml`, with a tag or commit of
Police in place of `<tag>`:

```yaml
include:
  - remote: https://raw.githubusercontent.com/CIC4DA/Police/<tag>/deploy/police.gitlab-ci.yml
```

Or copy [deploy/police.gitlab-ci.yml](deploy/police.gitlab-ci.yml) into the project. A
self-managed instance that blocks remote includes can mirror the file in a project of its
own and use `include: project:`.

> [!WARNING]
> The job runs only in merge request pipelines. If the project's own jobs run in branch
> pipelines, as jobs with no `rules` do, adding it starts a second pipeline for each
> merge request that holds only this job. GitLab then checks only that pipeline for
> "Pipelines must succeed", so a merge request with failing tests could be merged.
> Switch the project to merge request pipelines first, with GitLab's `workflow:rules`.
> Jobs with no `rules` then run in merge request pipelines; check that jobs with their
> own `rules`, `only` or `except` do too.
>
> ```yaml
> workflow:
>   rules:
>     - if: $CI_PIPELINE_SOURCE == "merge_request_event"
>     - if: $CI_COMMIT_BRANCH && $CI_OPEN_MERGE_REQUESTS
>       when: never
>     - if: $CI_COMMIT_BRANCH
> ```
>
> These rules stop tag pipelines, so add `- if: $CI_COMMIT_TAG` if you release from
> tags. A project that already has `workflow: rules:` should instead add this one rule at
> the top of its list, keeping its own rules:
>
> ```yaml
> - if: $CI_COMMIT_BRANCH && $CI_OPEN_MERGE_REQUESTS && $CI_PIPELINE_SOURCE == "push"
>   when: never
> ```
>
> Then make sure one of its rules admits merge request pipelines
> (`- if: $CI_PIPELINE_SOURCE == "merge_request_event"`), or those merge requests get no
> pipeline at all.

Override the job's keys in your own `.gitlab-ci.yml` as for any job. Pin `POLICE_VERSION`
to the tag your include uses; until Police has a release tag, `latest` means its newest
commit. Use `tags:` to pick a runner that can reach the model. If your `stages:` has no
`test`, set `stage:` here too.

```yaml
police-review:
  tags: [gpu-box]           # a runner that can reach the model
  variables:
    POLICE_VERSION: <tag>   # the tag the include uses
```

Then add these variables in Settings > CI/CD > Variables. Don't protect them: protected
variables aren't given to merge request pipelines from unprotected branches. Mask the
token and the API key.

- `POLICE_GITLAB_TOKEN`: a token with the `api` scope whose user is a Reporter of this
  project and nothing more: a project access token with the Reporter role, or the
  personal access token of a dedicated bot user. Never a real person's token. Comments
  are posted as this user. On gitlab.com, project access tokens need Premium or
  Ultimate. `CI_JOB_TOKEN` can't post comments.
- `POLICE_MODEL_URL` and `POLICE_MODEL`: the model, as for the CLI. For a hosted API,
  also `POLICE_MODEL_API_KEY`.

**Anyone who can push a branch can read these variables.** A merge request pipeline runs
the `.gitlab-ci.yml` of the merge request's source branch, and a branch can change it to
print or send them; masking only hides them in job logs. Running a pipeline in the
parent project for a merge request from a fork exposes them to the fork's author too.
That is why the token should be a Reporter's and nothing more.

GitLab's address comes from `CI_SERVER_URL`; set `POLICE_GITLAB_URL` only to use another.
If GitLab or the model uses a certificate from a private CA, add `POLICE_CA_BUNDLE` as a
variable of type File holding that CA's PEM certificates.

**The runner must reach the model.** gitlab.com's shared runners can't reach a model on
your own machine: use a self-hosted runner next to the model, or a hosted API. The runner
must also reach proxy.golang.org and sum.golang.org, from which the job downloads Police,
and a Go toolchain if the image is older than Police needs.

The job's timeout is 30 minutes, or the runner's maximum timeout if that is lower.
`POLICE_TIMEOUT` (25m in the template) stops the review in time to post what it found,
so keep it below the job's timeout. A `POLICE_TIMEOUT` set as a group or project CI/CD
variable wins over the template's.

Each run posts an inline discussion per finding, on the line it is about, and one summary
note, which later runs update in place. A rerun adds no duplicate comments. Findings
never fail the job, and with `allow_failure` a failed review shows as a warning instead
of failing the pipeline.

The job's `resource_group` runs one review of a merge request at a time. A new push
cancels a review that is still running only when the project's "Auto-cancel redundant
pipelines" setting is on, and either the project sets
`workflow:auto_cancel:on_new_commit: interruptible` or no job of the old pipeline that
isn't interruptible has started. Otherwise the next review waits for it to finish.
Either way, each run reviews the merge request's diff as it is when the run starts.

To try it outside CI, set `POLICE_GITLAB_URL` and `POLICE_GITLAB_TOKEN`, and quote the
reference for the shell:

```sh
./police review --mr 'group/project!42'
```

### .police.yml

A `.police.yml` at the root of a repository tunes its reviews. Police reads it from the
merge request's target branch, so a merge request can't change its own settings by
editing the file. It can still change the CI job, as above. Every key is optional; apart
from `ignore`, these are the defaults:

```yaml
enabled: true            # false turns reviews off
review:
  max_comments: 10       # findings posted as comments, up to 50; 0 posts only the summary
  min_severity: medium   # low, medium or high
  min_confidence: 0.7    # from 0 to 1
  skip_drafts: true      # leave draft merge requests alone
ignore:                  # files not to review, as globs from the repository root
  - "**/*.lock"
  - "vendor/**"
  - "**/*_generated.go"
```

`review.verify` and `rules_file` are accepted but not used yet.

### Limits

- Pipelines for merge requests from forks run in the fork, without this project's CI/CD
  variables, so those merge requests aren't reviewed. Running them in the parent project
  would expose the token, as above.
- A draft merge request is skipped unless `skip_drafts` is false.
- Merge train pipelines leave the job out, so a train never waits for a review.
