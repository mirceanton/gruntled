# gruntled

A private GitOps runner for [Terragrunt](https://terragrunt.gruntwork.io) and [OpenTofu](https://opentofu.org).

> **Status:** early development. Only a first version of `gruntled plan` exists, and there are no releases yet.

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

## Trying it

Build the image, then plan a repo whose units are under `infrastructure/`:

```sh
docker build --tag gruntled .
docker run --rm --volume "$PWD:/repo" --volume gruntled-cache:/root/.cache gruntled plan
```

Keep the cache volume between runs: Terragrunt stores providers there, and `.terragrunt-cache` in the repo links to them.

It prints each unit's status with its create, update and destroy counts, and exits 0 only if every unit was planned. A
unit with any other kind of resource change shows as `unknown` for now.

## Development

```sh
go test ./...    # unit tests
test/level1.sh   # builds the image and tests it against test/project, needs only Docker
test/check.sh    # checks test/project itself, without gruntled
```

## Documentation

- [Design](docs/design.md), including the [build plan](docs/design.md#12-build-plan)

## License

[MIT](LICENSE)
