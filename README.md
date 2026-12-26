# gruntled

A private GitOps runner for [Terragrunt](https://terragrunt.gruntwork.io) and [OpenTofu](https://opentofu.org).

> **Status:** early development. Only a first version of `gruntled plan` exists.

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
sudo mv gruntled /usr/local/bin/
```

`gruntled version` shows the versions of gruntled, Terragrunt and OpenTofu.

To try it without a release, build the image with `docker build --tag ghcr.io/mirceanton/gruntled:dev .` and use `dev` as
the version.

## Running

Go to the root of the repo you want to plan, whose units must be under `infrastructure/`, and run:

```sh
docker run --rm --tmpfs /tmp --volume "$PWD:/repo" --volume gruntled-cache:/root/.cache \
  ghcr.io/mirceanton/gruntled:<version> plan
```

With the binary, run `gruntled plan` there instead.

- `--tmpfs /tmp` keeps plan files in memory. They hold sensitive values in plain text until `gruntled` deletes them.
- `gruntled-cache` keeps providers between runs. `.terragrunt-cache` in the repo links to them, so later runs need it.

It prints each unit's status with a count for every kind of change, then the risk level of the whole run. It exits 0
only if every unit was planned. A unit is provisional when one it depends on also has changes, because applying those
can change its own plan.

## Development

```sh
go test ./...    # unit tests
test/level1.sh   # builds the image and tests it against test/project, needs only Docker
test/level2.sh   # the same tests and a few more, with encrypted state in an S3 container
test/check.sh    # checks test/project itself, without gruntled
```

## Documentation

- [Design](docs/design.md), including the [build plan](docs/design.md#12-build-plan)

## License

[MIT](LICENSE)
