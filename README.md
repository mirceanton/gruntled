<div align="center">

<img src="internal/ui/assets/icon.svg" alt="" width="96">

# Gruntled

A private GitOps runner for [Terragrunt](https://terragrunt.gruntwork.io) and [OpenTofu](https://opentofu.org).

</div>

> [!NOTE]
> **Status:** early development. Only first versions of `gruntled plan`, `gruntled apply`, `gruntled unblock`, `gruntled drift`,
> `gruntled serve` and `gruntled ui` exist.

Running Terragrunt from a public repo's CI tends to put full plans in public logs. `gruntled` runs it on your own
hardware instead. GitHub gets unit names, change counts, a risk level and a link. Full plans and errors stay in a
private UI.

## What it does

- **CLI:** `gruntled plan`, `apply` and `drift`, on a laptop or in CI.
- **Server:** containers you run once per repo, on plain Docker or Kubernetes. It plans pull requests, applies `main`,
  and runs scheduled applies and drift checks.
- **Private UI:** a read-only view of plans, errors, drift and run history.

Results come from Terragrunt's run report and OpenTofu's plan JSON, not from log text. A failed or blocked unit is
never reported as unchanged.

## Features

### Private UI

`gruntled ui` shows what needs attention, open pull requests, and every plan and error in full. It's read-only.

![The overview page of the private UI, with made-up runs](docs/images/overview.png)

![The page of a pull request's plan in the private UI](docs/images/run.png)

> [!WARNING]
> **The UI has no login of its own**, and everyone who can reach it can read every plan. Publish it on `127.0.0.1` only, or
> put it [behind a proxy with a login](docs/server.md#private-ui).

```sh
docker run --rm --read-only --publish 127.0.0.1:8080:8080 \
  --volume "$HOME/.local/state/gruntled:/data/results:ro" ghcr.io/mirceanton/gruntled:<version> ui
```

### PR Comments & Checks

Each pull request that changes infrastructure files gets one comment, updated in place, and the check `gruntled plan`. They
show only unit names, statuses, change counts, the risk level and a link to the private UI. Forks are never planned.

![The comment that gruntled posts on a pull request](docs/images/pr-comment.png)

![The gruntled plan check of a commit on GitHub](docs/images/pr-check.png)

The check passes on low or medium risk, is neutral on high risk (something is destroyed, replaced or forgotten), and fails
if not every unit was planned.

To plan the newest commit again, for example after a provider had a timeout, comment `/gruntled-retry` or use the button **Retry** in the private UI.

### Server

The server can also apply the branch on each push or on a schedule, and check for drift. [Deploying it](docs/deployment.md)
has examples for Docker Compose and Kubernetes, and [The server and the UI](docs/server.md) explains how it behaves.

#### Environment variables

Secrets aren't variables. They are files in `GRUNTLED_SECRETS_DIR`, see [Deploying the server](docs/deployment.md).
Periods are a number of days, such as `90d`, or a duration such as `12h`. Some variables also apply to the CLI and the UI.

| Variable | Default | Description |
|---|---|---|
| `GRUNTLED_REPO` | required | Repo to run, as `owner/name` |
| `GRUNTLED_GITHUB_APP_ID` | required | ID of the GitHub App |
| `GRUNTLED_PUBLIC_URL` | required by `serve` | Base URL for links. The UI answers to this host too |
| `GRUNTLED_BRANCH` | `main` | Branch to apply, and that pull requests must target to be planned |
| `GRUNTLED_INFRA_PATHS` | `root.hcl,infrastructure/**` | Paths that trigger runs, separated by commas. See the [design](docs/design.md#10-configuration) for the patterns |
| `GRUNTLED_POLL_INTERVAL` | `1m` | How often GitHub is polled |
| `GRUNTLED_APPLY_ON_PUSH` | `false` | Apply when the branch changes. `true` or `false` |
| `GRUNTLED_APPLY_SCHEDULE` | empty | Cron schedule for full applies |
| `GRUNTLED_DRIFT_SCHEDULE` | empty | Cron schedule for drift checks |
| `GRUNTLED_DRIFT_ISSUE` | `false` | Keep one GitHub issue about drift. Needs `GRUNTLED_DRIFT_SCHEDULE` |
| `GRUNTLED_RUN_TIMEOUT` | `30m` | Limit for one attempt of the server. Set it higher than your longest apply |
| `GRUNTLED_RETRY_MAX_ATTEMPTS` | `3` | Apply attempts, including the first |
| `GRUNTLED_RETRY_INITIAL_BACKOFF` | `1m` | Wait before the first retry |
| `GRUNTLED_RETRY_MAX_BACKOFF` | `15m` | Longest wait between retries |
| `GRUNTLED_SHUTDOWN_TIMEOUT` | `15m` | How long the server may take to stop. The container's stop timeout must be a minute longer |
| `GRUNTLED_HEARTBEAT_URL` | empty | Called after each successful poll |
| `GRUNTLED_RETAIN_APPLIES` | `90d` | How long to keep applies |
| `GRUNTLED_RETAIN_RUNS` | `30d` | How long to keep other runs |
| `GRUNTLED_UI_ADDRESS` | `127.0.0.1:8080`, `:8080` in the image | Where `gruntled ui` listens |
| `GRUNTLED_METRICS_ADDRESS` | `127.0.0.1:8081`, `:8081` in the image | Where the server answers for metrics and health |
| `GRUNTLED_SECRETS_DIR` | `/secrets` | Where secret files are read from |
| `GRUNTLED_RESULTS_DIR` | `/data/results` in the image, else `$XDG_STATE_HOME/gruntled` or `~/.local/state/gruntled` | Where runs are saved |
| `GRUNTLED_SCRATCH_DIR` | `/scratch` in the image, else the system's temporary directory | Where plan files are kept during a run |
| `GRUNTLED_WORK_DIR` | `/data/work` | Where the server keeps its clone and checkouts |
| `GRUNTLED_CACHE_DIR` | `/data/cache` | Where the server keeps providers |
| `GRUNTLED_REQUESTS_DIR` | `/data/requests` | Where the UI asks the server to plan a pull request again |
| `GRUNTLED_STATE_DIR` | `/data/state`, CLI: `infrastructure/.gruntled` | Where blocks are kept, and what the server has applied |
| `TZ` | `UTC` | Time zone of the schedules and the UI |

## Installation

Pick a version from the [releases](https://github.com/mirceanton/gruntled/releases).

**Image**, for amd64 and arm64, with Terragrunt, OpenTofu and git:

```sh
docker pull ghcr.io/mirceanton/gruntled:<version>
```

**Binary**, for Linux (`amd64`, `arm64`) and Intel Macs (`darwin_amd64`). It needs Terragrunt and OpenTofu on your `PATH`:

```sh
curl -fLo gruntled https://github.com/mirceanton/gruntled/releases/download/<version>/gruntled_linux_amd64
chmod +x gruntled
sudo mkdir -p /usr/local/bin
sudo mv gruntled /usr/local/bin/
```

On a Mac with Apple silicon, use the image or `go install -ldflags "-X main.version=<version>" github.com/mirceanton/gruntled@<version>`.

To plan a repo whose units are under `infrastructure/`, run this in its root:

```sh
mkdir -p "$HOME/.local/state/gruntled"
docker run --rm -it --tmpfs /scratch --volume "$PWD:/repo" --volume gruntled-cache:/root/.cache \
  --volume "$HOME/.local/state/gruntled:/data/results" ghcr.io/mirceanton/gruntled:<version> plan
```

[Running gruntled yourself](docs/cli.md) covers planning, applying and recovering a state.

## Development

```sh
go test ./...    # unit tests
test/level1.sh   # builds the image and tests it against test/project, needs only Docker
test/level2.sh   # the same tests and a few more, with encrypted state in an S3 container
test/level3.sh   # runs the image as a server against a fake GitHub
test/check.sh    # checks test/project itself, without gruntled
```

After changing the UI's templates or styles, run `internal/ui/build-css.sh` and commit the stylesheet. It downloads Tailwind's
standalone program, so it needs no Node.

## Documentation

- [Running gruntled yourself](docs/cli.md)
- [The server and the UI](docs/server.md)
- [Deploying the server](docs/deployment.md)
- [Design](docs/design.md), including the [build plan](docs/design.md#12-build-plan)

## License

[MIT](LICENSE)
