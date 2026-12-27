# gruntled

A private GitOps runner for [Terragrunt](https://terragrunt.gruntwork.io) and [OpenTofu](https://opentofu.org).

> **Status:** early development. Only first versions of `gruntled plan`, `gruntled drift`, `gruntled serve` and
> `gruntled ui` exist.

Running Terragrunt from a public repo's CI tends to put full plans in public logs. `gruntled` runs it on your own
hardware instead. GitHub gets unit names, change counts, a risk level and a link. Full plans and errors stay in a
private UI.

## What it will do

- **CLI:** `gruntled plan`, `apply` and `drift`, on a laptop or in CI.
- **Server:** containers you run once per repo, on plain Docker or Kubernetes. It plans pull requests, applies `main`,
  and runs scheduled applies and drift checks.
- **Private UI:** a read-only view of plans, errors, drift and run history.

Results come from Terragrunt's run report and OpenTofu's plan JSON, not from log text. A failed or blocked unit is
never reported as unchanged.

## What it won't do

It has no approval step, policy engine or multi-repo support, and it never plans pull requests from forks.

## Installing

Pick a version from the [releases](https://github.com/mirceanton/gruntled/releases).

**Image**, for amd64 and arm64. It includes Terragrunt, OpenTofu and git:

```sh
docker pull ghcr.io/mirceanton/gruntled:<version>
```

**Binary**, for macOS (`darwin`) and Linux on `amd64` and `arm64`. It needs Terragrunt and OpenTofu on your `PATH`, ideally
the versions that the image has:

```sh
curl -fLo gruntled https://github.com/mirceanton/gruntled/releases/download/<version>/gruntled_darwin_arm64
chmod +x gruntled
sudo mkdir -p /usr/local/bin
sudo mv gruntled /usr/local/bin/
```

`gruntled version` shows the versions of gruntled, Terragrunt and OpenTofu.

To try it without a release, build the image with `docker build --tag ghcr.io/mirceanton/gruntled:dev .` and use `dev` as
the version.

## Running

Go to the root of the repo you want to plan, whose units must be under `infrastructure/`, and run:

```sh
mkdir -p "$HOME/.local/state/gruntled"
docker run --rm -it --tmpfs /scratch --volume "$PWD:/repo" --volume gruntled-cache:/root/.cache \
  --volume "$HOME/.local/state/gruntled:/data/results" ghcr.io/mirceanton/gruntled:<version> plan
```

With the binary, run `gruntled plan` there instead.

- `-it` gives `gruntled` a terminal. Full plans are printed only on a terminal, so leave it out in CI.
- `--tmpfs /scratch` keeps plan files in memory. They hold sensitive values in plain text until `gruntled` deletes them.
- `/data/results` is where runs are saved. Without that mount they are lost with the container.
- `gruntled-cache` keeps providers between runs, so they are downloaded only once.

On a terminal it prints every unit's full plan or error, then a summary. Anywhere else, such as a pipe, a file or a CI
log, it prints only the summary. It does the same on a terminal when `CI` is set to anything but `false`. Add
`--output full` to print everything anyway. Each run is saved in its own directory under `runs/`:

- `summary.json` is safe to publish.
- `private/` has the full plans, errors and log. Plans hide only the values marked sensitive, so keep it private.
- `run.json` says when the run started and ended, and how.

Outside a container, runs are saved in `$XDG_STATE_HOME/gruntled`, or `~/.local/state/gruntled`, and plan files go to the
system's temporary directory. Set `GRUNTLED_RESULTS_DIR` and `GRUNTLED_SCRATCH_DIR` to change that. Plan files are deleted
even after a failure or Ctrl-C, but not if `gruntled` is killed with SIGKILL or the power goes out. If that happens, delete
the directory named after the run, such as `20261226T140312Z-plan`, yourself. Only `gruntled serve` deletes old runs.

The summary shows each unit's status with a count for every kind of change, then the risk level of the whole run. A unit
is provisional when one it depends on also has changes, because applying those can change its own plan. The command
exits 0 only if every unit was planned.

Every run covers every unit in full. Terragrunt's filter files and variables such as `TG_FILTER` are ignored, and a
`.terragrunt-excludes` file stops the run. A unit that has an `exclude` block for plans, or is planned with arguments
such as `-target` or `-refresh=false`, is reported as unknown. So is a unit that Terragrunt skips, for example because
it is behind a link to a directory or its file is called `terragrunt.hcl.json`. The
[design](docs/design.md#full-coverage) has the details.

Every run downloads module sources again, because Terragrunt's cache can hide changes to a module. The downloads go to a
new directory in `infrastructure/.terragrunt-cache`, which is deleted afterwards. Existing caches aren't used or changed,
so a unit whose state is in its cache, because it has no backend, looks as if it was never applied. `TG_SOURCE` and
`TG_SOURCE_MAP` are ignored. A submodule under `infrastructure/` that isn't checked out is reported as unknown.

The `tofu` on the `PATH` must be OpenTofu itself, not a version manager's shim or a wrapper script. Those can add arguments
after `gruntled` has checked them, so a partial plan could count as a full one.

To check for drift, run `gruntled drift` in a checkout of what was last applied, because changes that aren't applied yet
count as drift too. It plans every unit and prints the same output, plus a result:

| Result | Meaning | Exit code |
|---|---|---|
| `clean` | Every unit was planned, and none has changes | 0 |
| `drifted` | Every unit was planned, and at least one has changes | 2 |
| `incomplete` | A unit failed, was blocked or is unknown, even if others have changes | 1 |

## Private UI

`gruntled ui` shows saved runs in the browser: what needs attention, open pull requests, and every plan and error in full.

> [!WARNING]
> **The UI has no login of its own.** Everyone who can reach its port can read every plan, including values that a provider
> forgot to mark as sensitive. Publish it on `127.0.0.1` only, as below, or put it behind a reverse proxy that asks for a login
> and is the only one that can reach it.

```sh
docker run --rm --read-only --publish 127.0.0.1:8080:8080 \
  --volume "$HOME/.local/state/gruntled:/data/results:ro" ghcr.io/mirceanton/gruntled:<version> ui
```

Then open <http://localhost:8080>. With the binary, run `gruntled ui`, which listens on `127.0.0.1:8080` only.

- Give the container nothing but the results, read-only. It needs no secrets, and refuses to start if it finds the server's.
- Behind a reverse proxy, set `GRUNTLED_PUBLIC_URL` to the URL that readers open, such as `https://gruntled.example.com`, and
  let the proxy pass on the `Host` header. Under any other name than that, `localhost` or an IP address, the UI refuses to
  answer, because a website could otherwise read it through your browser.
- `GRUNTLED_UI_ADDRESS` changes where it listens, and `TZ`, such as `Europe/Bucharest`, the time zone it shows.
- `/healthz` is for health checks. In Docker, add `--health-cmd "gruntled health ui"`.

Nothing in the UI can change anything. The pages also work without JavaScript.

## Server

`gruntled serve` isn't ready for real use yet, and its deployment isn't documented. This is how to watch it and limit what it stores:

- `GRUNTLED_METRICS_ADDRESS` is where it answers `/metrics` for Prometheus and `/healthz` for health checks: `127.0.0.1:8081`, or
  `:8081` in the image. Nothing private is served there, but there is no login either, so don't publish the port. The
  [design](docs/design.md#metrics) lists the metrics.
- `--health-cmd "gruntled health serve"` lets Docker check it. It is healthy as long as it keeps polling, even without GitHub.
- `GRUNTLED_RETAIN_APPLIES` (`90d`) and `GRUNTLED_RETAIN_RUNS` (`30d`) say how long applies and other runs are kept. The last run of
  each kind with each result always stays, and so does that of each open pull request.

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

- [Design](docs/design.md), including the [build plan](docs/design.md#12-build-plan)

## License

[MIT](LICENSE)
