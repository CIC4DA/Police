# Police

Police reviews code changes with a language model that you run yourself. It reads a
unified diff, asks the model about each changed file, and prints the problems it finds
with the file and line they are on.

It is a command-line tool that works with any OpenAI-compatible API, such as a local
[Ollama](https://ollama.com). In GitLab CI, or as a webhook server, it also posts its
findings on merge requests.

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

## Running as a webhook server

`police serve` reviews a project's merge requests as GitLab's webhook reports them, with
no CI job. It reviews a merge request when it is opened, reopened, marked ready or pushed
to, and when someone comments `/police review` on a line of its own, outside code blocks.
That comment reviews a draft too.

A newer push stops the review of the older one from posting anything, and the newer one is
reviewed next. At most `POLICE_MODEL_CONCURRENCY` reviews run at once, never two of one
merge request; the others wait, and up to 100 merge requests can wait. Findings are posted
as in CI: an inline discussion per finding and one summary note, updated in place, with no
duplicates on a re-push. The [`.police.yml`](#policeyml) on the target branch tunes the
review.

```sh
export POLICE_WEBHOOK_SECRET=...   # a long random string, such as from openssl rand -hex 32
export POLICE_GITLAB_URL=https://gitlab.example.com
export POLICE_GITLAB_TOKEN=...     # a token with the api scope
export POLICE_MODEL_URL=http://localhost:11434/v1
export POLICE_MODEL=qwen2.5-coder:7b

./police serve
```

| Variable | What it sets |
|---|---|
| `POLICE_WEBHOOK_SECRET` | Required. The webhook's secret token; an event without it gets 401 |
| `POLICE_GITLAB_URL` | Required. GitLab's address, such as `https://gitlab.example.com` |
| `POLICE_GITLAB_TOKEN` | Required. A token with the `api` scope whose user is a Reporter of each project and nothing more; comments are posted as this user. A project access token works only for its own project, so for several projects use a dedicated bot user's personal access token |
| `POLICE_MODEL_URL`, `POLICE_MODEL` | Required. The model, as for the CLI; `--model-url` and `--model` override them |
| `POLICE_MODEL_API_KEY` | Sent as a bearer token if set, for a hosted API |
| `POLICE_LISTEN` | The address to listen on, `:8080` by default; `--listen` overrides it |
| `POLICE_MODEL_CONCURRENCY` | How many reviews run at once, 1 by default; `--concurrency` overrides it. With Ollama, raise `OLLAMA_NUM_PARALLEL` to match: otherwise the extra reviews wait in Ollama's queue, and the wait counts against each model call's 5-minute timeout |
| `POLICE_TIMEOUT` | Each review's limit, such as `25m`; a review that runs out posts what it found so far, even after a newer push, whose review then replaces its summary. Unset or `0` means no limit; `--timeout` overrides it |
| `POLICE_CA_BUNDLE` | A PEM file of extra CA certificates, for a GitLab or model behind a private CA |

`HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` are honoured. Police logs to stderr, each line
with its time; `--verbose` adds debug lines, such as ignored events. The token and the API
key stay on the server, so unlike the CI job's variables, they are out of reach of anyone
who can push a branch.

Then add a webhook in the project's Settings > Webhooks:

- URL: `http://HOST:8080/webhooks/gitlab`, with the host and port at which GitLab reaches
  Police.
- Secret token: the value of `POLICE_WEBHOOK_SECRET`.
- Trigger: "Merge request events" and "Comments", plus "Confidential comments" for
  `/police review` in internal notes.

On self-managed GitLab, if Police is on the local network, an administrator must turn on
"Allow requests to the local network from webhooks and integrations" in Admin > Settings >
Network > Outbound requests, or GitLab refuses the URL.

`GET /healthz` answers 200 with `ok` while the server runs, for a health check or a load
balancer.

Use the CI job or `police serve` on a project, not both: each would review every merge
request, and the two would race to post.

Stop Police with `docker stop -t 75`, or any SIGTERM with 75 seconds before a kill. It
then stops taking events, drops the reviews still waiting, and gives the running ones 65
seconds to post what they found, with a summary that says the review stopped early.
Docker's default of 10 seconds would cut them off. It exits with 0 when they finish in
time, 1 if they don't, and 2 for a configuration mistake. The reviews a restart drops are
logged; a new push or a `/police review` comment brings them back.

Police serves plain HTTP. If GitLab reaches it across a network you don't trust, put a
reverse proxy that terminates TLS in front of it, since the secret token travels in a
header. Behind a proxy, the remote address in Police's log is the proxy's.

### Running in Docker

The [Dockerfile](Dockerfile) builds an image that runs `police serve`. Building it needs
only Docker:

```sh
docker build --build-arg VERSION=v0.1.0 -t police .
```

`VERSION` is what `police version` prints; without it, `dev`. The image holds only the
static `police` binary, on Google's distroless `static-debian13` base: CA certificates
for public hosts and time zone data, but no shell or package manager. It runs as user
65532, not root, and serves on port 8080.

Put the settings in a file, one `NAME=value` per line. Docker keeps quotes as part of the
value, so leave them out, and put comments on lines of their own:

```sh
# police.env
POLICE_WEBHOOK_SECRET=...
POLICE_GITLAB_URL=https://gitlab.example.com
POLICE_GITLAB_TOKEN=...
POLICE_MODEL_URL=http://host.docker.internal:11434/v1
POLICE_MODEL=qwen2.5-coder:7b
```

Then start Police:

```sh
docker run -d --name police -p 8080:8080 --env-file police.env \
  --restart unless-stopped --stop-timeout 75 police
```

`--env-file` keeps the secrets out of shell history; never put them in the image.
`--restart unless-stopped` starts Police again whenever it exits, until you stop it, so a
configuration mistake makes it restart over and over: `docker logs police` shows its log
and says what is wrong. `--stop-timeout 75` gives Police the 75 seconds it needs to stop,
as above, so a plain `docker stop police` or `docker restart police` is enough. Stop a
container started without it with `docker stop -t 75 police`. Leave `POLICE_LISTEN` at
its default of `:8080`, and to use another port on the host, change `-p`, such as
`-p 9000:8080`.

With Docker Desktop, `http://host.docker.internal:11434/v1` reaches an Ollama on the
Docker host. On Linux, also pass `--add-host=host.docker.internal:host-gateway`, and set
Ollama's `OLLAMA_HOST` to an address the container can reach, since Ollama listens only
on 127.0.0.1 by default.

For a GitLab or model behind a private CA, mount the CA's PEM file read-only and name it
in `POLICE_CA_BUNDLE`. User 65532 must be able to read the file, such as with mode 644:

```sh
docker run -d --name police -p 8080:8080 --env-file police.env \
  --restart unless-stopped --stop-timeout 75 \
  -v ./ca.pem:/etc/police/ca.pem:ro -e POLICE_CA_BUNDLE=/etc/police/ca.pem police
```

The file must exist before `docker run`: Docker creates a missing one as a directory, and
Police then exits with 2 and "is a directory".

The image has no `HEALTHCHECK`, as it has no shell or curl to run one. Point the
orchestrator's HTTP check, such as a Kubernetes `httpGet` probe, at `/healthz` instead.

The entry point is `police` and the default command `serve`, so a command given after the
image replaces it:

```sh
docker run --rm police version
git diff main | docker run --rm -i --env-file police.env police review
```
