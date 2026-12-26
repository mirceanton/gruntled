# AGENTS.md

`gruntled` is a Go CLI and server that wraps Terragrunt. It is at the design stage: no code exists yet.

[docs/design.md](docs/design.md) is the source of truth. Read the sections covering your task before writing code, and
build in the order of its build plan (section 12), starting at phase 1. Phase 0 is done separately in the Terraform repos.
When a change departs from the design, update the design in the same commit.

## Invariants

- **Public-safe output.** Everything sent to GitHub goes through `PublicSummary`: unit names, counts, statuses, risk
  and a link. Error text, resource names and plan contents belong in the private bundle.
- **Fail closed.** A unit counts as unchanged only when the report says `succeeded`, its plan JSON exists and every
  count is zero. Anything missing or unrecognised is `unknown`.
- **Child environment is an allowlist.** In server mode, Terragrunt receives only the Terragrunt secrets and fixed
  settings.
- **Applies run fresh.** Use `run --all -- apply`, because a saved plan may contain a dependency's mock value.

## Tool behaviour that will surprise you

Observed with Terragrunt 1.2.0 and OpenTofu 1.13.2:

- Terragrunt exits 0 after an interrupted apply, even when its report lists failed units. The report decides the result.
- Imports and moves have the action `no-op` in plan JSON. Check `importing` and `previous_address` as well.
- `--json-out-dir` writes sensitive values in plain text, even with plan encryption on. Keep those files in scratch
  storage and delete them after counting.
- A failed state save leaves `errored.tfstate` inside `.terragrunt-cache`. Search for it before any cleanup.

## Testing

Test against real Terragrunt with throwaway `terraform_data` units and local state, which need no credentials or
provider downloads. Real infrastructure and its credentials stay out of tests.

This repo is public: keep secrets, real plan output and private hostnames out of code, fixtures and docs.
