# AGENTS.md

`gruntled` is a Go CLI and server that wraps Terragrunt. It is being built one GitHub issue at a time, so parts of
the design don't exist yet.

[docs/design.md](docs/design.md) is the source of truth. Read the sections covering your task before writing code, and
build in the order of its build plan (section 12), starting at phase 1. Phase 0 is done separately in the Terraform repos.
When a change departs from the design, update the design in the same commit.

For UI work, match the existing pages in `internal/ui` and follow section 11 of the design.

## Invariants

- **Public-safe output.** Everything sent to GitHub goes through `PublicSummary`: unit names, counts, statuses, risk
  and a link. Error text, resource names and plan contents belong in the private bundle.
- **Fail closed.** A unit counts as unchanged only when the report says `succeeded`, its plan JSON exists and every
  count is zero. Anything missing or unrecognised is `unknown`.
- **Child environment is an allowlist.** In server mode, Terragrunt receives only the Terragrunt secrets and fixed
  settings.
- **Applies run fresh.** Use `run --all -- apply`, because a saved plan may contain a dependency's mock value.

## Tool behaviour that will surprise you

Observed with Terragrunt 1.2.4 and OpenTofu 1.13.14:

- Terragrunt exits 0 after an interrupted apply, even when its report lists failed units. The report decides the result.
- Terragrunt kills OpenTofu 30 seconds after it is interrupted itself, and a second interrupt makes OpenTofu stop without
  saving its state. During an apply, only `gruntled`'s stand-in may interrupt OpenTofu.
- Imports and moves have the action `no-op` in plan JSON. Check `importing` and `previous_address` as well.
- `--json-out-dir` writes sensitive values in plain text, even with plan encryption on. Keep those files in scratch
  storage and delete them after counting.
- Many Terragrunt settings hide units from both `run --all` and `find`, and plan JSON doesn't say that `-target` or
  `-refresh=false` narrowed it. "Full coverage" in section 5 of the design has the rules. Check them when a tool version changes.
- Terragrunt keeps using its cached copy of a module that changed. `--source-update` fixes that, but deletes any state in the
  cache, so `gruntled` uses a new `--download-dir` for each run.
- Terragrunt fills in `mock_outputs` during an apply too, often without a word, unless
  `mock_outputs_allowed_terraform_commands` forbids it. `mocks.go` finds out by evaluating the blocks with and without them.
- A failed state save leaves `errored.tfstate` inside `.terragrunt-cache`. Search for it before any cleanup.

## Portability

Plain Docker is the baseline. Anything Kubernetes provides, such as signals, secrets or single-instance guarantees, needs
a Docker equivalent.

## Testing

Prove changes end to end by running the image in Docker, at the levels in section 13 of the design. A change is done when
every level it affects passes, including the failure cases. You can start whatever containers levels 1 to 3 need without
asking. They need no credentials: use the throwaway project in `test/project/`, and add a scenario to it when a change
needs a case it lacks. `test/check.sh` checks the project and its scenarios without `gruntled`.

- The Docker host also runs unrelated containers. Prefix everything you create with `gruntled-test-`, publish ports on
  `127.0.0.1` only, and stop or remove only what carries that prefix.
- For an S3 backend, use `rustfs/rustfs`. It enforces the conditional writes that `use_lockfile` depends on. MinIO's
  image on quay.io needs a login.
- If Docker isn't running, say so and stop. Unit tests alone don't show that a change works.

Run against the real Terraform repos only when the user asks and supplies credentials, and only with `gruntled plan`.
Applying to real infrastructure is the user's call, every time.

This repo is public: keep secrets, real plan output and private hostnames out of code, fixtures and docs.
