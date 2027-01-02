# gruntled: design

A private GitOps runner for Terragrunt and OpenTofu.

Status: agreed design, being built in the order of section 12. First versions of `gruntled plan`, `gruntled apply`,
`gruntled unblock`, `gruntled drift`, `gruntled serve` and `gruntled ui` exist. The server applies when `main` changes or on a
schedule if that is turned on, and checks for drift on a schedule. Date: 2026-12-28.

## 1. Summary

`gruntled` is one Go binary with two uses:

- **CLI:** `gruntled plan`, `apply` and `drift`, on a laptop or in CI.
- **Server:** `gruntled serve` and `gruntled ui`, run as containers once per repo, on plain Docker or Kubernetes. It polls GitHub, plans PRs, applies `main`, runs schedules and shows full plans in a private UI.

GitHub only ever receives unit names, counts, statuses, a risk level and a link.

### Goals

- Keep plan contents and error text out of public GitHub.
- Replace three diverged sets of workflows and scripts with one tool.
- Take results from structured data, never from log text or exit codes alone.
- Never report a failed or blocked unit as "no changes" or "no drift".
- Keep working from a laptop when the server is down.
- Run on plain Docker. Kubernetes is one way to deploy it, never a requirement.

### Non-goals

- Multiple repos per deployment, an operator, a policy engine, plugins, or Terraform Cloud compatibility.
- An apply button or approval step. The only thing that the UI can ask for is another plan.
- Deciding how Renovate merges. That belongs in `renovate-config`.
- Backing up state.
- Destroying resources of deleted units (see section 11).

## 2. Decisions

| Topic | Decision |
|---|---|
| Scope of runs | Every plan, apply and drift check covers all units |
| Apply trigger | Any push to `main` that touches infrastructure paths, with or without a PR |
| Destroys | Flagged, never held. `prevent_destroy` protects irreplaceable resources |
| PRs | Same-repo branches only, including bots. Forks are never planned |
| Runtime | Any container runtime. The app never calls the Kubernetes API |
| Concurrency | One instance per volume, one in-memory queue, one run at a time |
| State | Cloudflare R2 with `use_lockfile`, encrypted by OpenTofu |
| State backup | Outside the app: a daily copy from R2 to the versioned B2 buckets |
| Tools | Terragrunt, OpenTofu and git baked into the image |
| Secrets | Mounted as files and re-read before every run |
| Storage | Plain files on a local volume, no database |
| Retries | Configurable count with exponential backoff |
| GitHub output | One check run and one comment, updated in place |
| Forge support | GitHub only, behind an interface |
| Drift alerts | Metrics always, GitHub issue optional |
| UI stack | Go templates, Tailwind CSS and Basecoat, with a little plain JavaScript. All embedded in the binary |
| UI login | Left to a reverse proxy or ingress. The app has none |
| LLM summary | Later, optional, private UI only |

**Accepted consequences:**

- A push to the TrueNAS or MikroTik repo also reverts drift in unrelated units. The PR plan shows this, because it covers every unit.
- A commit that reaches `main` without a PR is applied without a reviewed plan.

## 3. What was tested

Tested locally with Terragrunt 1.2.4 and OpenTofu 1.13.14, using throwaway units with local, fake and containerised S3 backends.

| Finding | Effect on the design |
|---|---|
| After SIGTERM or SIGINT mid-apply, Terragrunt **exited 0** while its report listed one unit as `failed` and one as `early exit` | The report decides the result. Exit code 0 is never enough |
| In that test, the unit marked `failed` had in fact finished and saved its state | An interrupted unit is reported as failed, but may have been applied. Applying again fixes it |
| 30 seconds after an interrupt, Terragrunt kills OpenTofu, even while it saves state. OpenTofu stops without saving when it is interrupted twice | Never interrupt Terragrunt while something is being applied, see section 9 |
| Terragrunt also reports `succeeded` for an apply whose error is ignored, and for one that an `exclude` block with `no_run` skipped | Record how OpenTofu's own apply ended |
| Terragrunt fills in mocks during an apply if a dependency has no outputs, `skip_outputs` is set or the block is disabled. With a merge strategy it fills in single ones without a word | Evaluate the dependencies with and without mocks before each apply, see section 5 |
| Failed and blocked units have no plan JSON file | A missing file is an error, never "no changes" |
| When an `errors { ignore }` block matches a failed plan, the report says `succeeded` and the plan JSON has `errored: true` | A plan with `errored: true` is invalid, never "no changes" |
| `terragrunt find` also lists stacks, and lists the units a stack generates only once a run has generated them | Skip stacks, and run `find` after the plan |
| An import has the action `no-op`, plus an `importing` field | Check `importing` separately from the action |
| A move has the action `no-op`, plus `previous_address` | Count moves separately |
| Replacement is `["delete","create"]` or `["create","delete"]` | Handle both orders |
| Replacing a resource that has `lifecycle { destroy = false }` is `["forget","create"]`, with or without `create_before_destroy` | Count one forget and one create. The reverse order was never seen, so it is unrecognised |
| Output-only changes have no resource changes, only `output_changes` | Count outputs separately |
| `tofu state push` refuses an encrypted `errored.tfstate`, because it reads the file without the encryption settings | Decrypt a copy first, see section 9 |
| When the storage fails during an apply, OpenTofu can't release its lock either | Recovery starts with removing that lock |
| If OpenTofu can't write `errored.tfstate`, it prints the state and exits 1 like for any failure. On a full disk, an empty file stays | Keep what it prints until recovery, and don't trust an empty file |
| If it can't even create that file, it can say that the state was written there and print nothing | Any message about a state that wasn't saved blocks applies, with or without a file |
| Without `-auto-approve`, `tofu apply` asks after it has locked the state and planned, and before it changes anything. It reads the answer from a pipe too, and doesn't ask if there is nothing to change | Use this as the point for the last checks, see section 9 |
| `tofu state pull` in an empty directory reads another workspace if `TF_WORKSPACE` is set | Leave it empty for that command |
| If the state's PUT fails but its lock can be released, an apply that waits for the lock goes on with the old state | Check for blocks again after the lock is taken |
| Encrypted state worked with `dependency` outputs, on a local backend and on S3-style storage (RustFS) | Encryption is viable. Repeat the test on R2 |
| With `use_lockfile` on RustFS, a second apply of the same unit was refused while the first ran | Locking can be tested fully in Docker |
| With plan encryption on, saved plans are encrypted but `--json-out-dir` files are **plain text** | Write JSON to memory-backed storage and delete it after counting |
| Since OpenTofu 1.13.12, `tofu show` can't show a saved plan unless the directories of its modules exist below the current one | Show it in a directory with links to them, see "Plan" in section 5 |
| Since OpenTofu 1.13.11, an interrupt sometimes prints only `Stopping operation...`, without `Interrupt received.`. It still saves the state | Don't rely on either text |
| When a state save fails, `errored.tfstate` is written inside `.terragrunt-cache` | Look for it after every apply, before any cleanup |
| With state encryption on, `errored.tfstate` is encrypted too | It can safely stay on the volume until recovery |
| Filter files, exclude files and many variables hide units from both `run --all` and `find` | Remove those settings, and look for units on disk too |
| A plan made with `-target`, `-exclude` or `-refresh=false` has the same JSON as a full one | Check the arguments OpenTofu is given |
| Terragrunt and OpenTofu keep using their copy of a remote module after it changes, unless it is pinned to another version | Download sources again in every run |
| `--source-update` deletes everything in a unit's cache, including `errored.tfstate` and the state of a unit without a backend | Never use it. Use a new download directory |
| A dependent unit was planned with a mock value, and the report didn't say so | Mark dependents of changed units as provisional |

**Not tested yet:** locking and encryption on R2, and signal behaviour with real providers.

## 4. Architecture

```
GitHub  <--- poll, check run, comment, issue --->  runner container
                                                    | forge client
                                                    | scheduler + queue
                                                    | executor -> terragrunt -> tofu
                                                    v
                                         volume: /data/results, /data/requests
                                                    | results read-only, requests read and write
                                                    v
browser -> reverse proxy (login) ---------->  ui container
```

### Containers

Both containers use the same image.

| | `runner` (`gruntled serve`) | `ui` (`gruntled ui`) |
|---|---|---|
| Credentials | Infrastructure secrets, GitHub App key | None |
| `/data/results` | Read and write | Read-only |
| `/data/requests` | Read and write | Read and write, or not mounted. Then nothing can be retried in the UI |
| `/data/work`, `/data/cache`, `/data/state` | Read and write | Not mounted |
| `/scratch` (memory-backed) | Read and write | Not mounted |
| Port | Metrics and health | HTTP UI and health |

### Volume layout

```
/data/results/runs/<run-id>/       run.json, summary.json, private/
/data/results/status.json          what the UI can't learn from runs, see section 6
/data/requests/retry-<run-id>      empty file with which the UI asks for another plan, see "Retries of plans" in section 5
/data/work/repo.git                bare clone
/data/work/apply/                  apply checkout, kept until the run is resolved, see "Apply" in section 5
/data/work/plan/                   checkout of plans and drift checks, deleted before the next one
/data/work/unsaved-state/          states that hooks of plans couldn't save, kept until the operator deletes them, see section 9
/data/work/last-problem.txt        details of the server's last problem, private
/data/work/.gruntled               says that gruntled created the files above and can delete them
/data/cache/providers              provider cache
/data/state/runner.lock            locked while a server runs, see "Deployment"
/data/state/pull-requests.json     which answers open PRs already have, and their attempts, see "Queue" and "Attempts"
/data/state/last-applied.json      last commit applied successfully, the attempts since and the last drift check, see "Apply" in section 5
/data/state/blocked/               one record for each state that may not be saved, see section 9
/data/state/apply-journal          what the server's last apply began and saved, see "Crash recovery" in section 9
/scratch/<run-id>/                 saved plans and plan JSON
```

A run also creates `.terragrunt-cache/gruntled-*` in the working directory for downloads, and deletes it like its scratch files.
It isn't in scratch, because modules and providers can be too large for memory. If the server is killed, it stays in the plan
checkout until that is deleted before the next plan, see "Cleaning up" in section 5. The one of an apply is called `gruntled-apply-*` and stays unless every unit was
applied, see section 5.

The image sets `GRUNTLED_RESULTS_DIR=/data/results` and `GRUNTLED_SCRATCH_DIR=/scratch`. Without them, the CLI saves results
in `$XDG_STATE_HOME/gruntled`, or `~/.local/state/gruntled`, and uses the system's temporary directory for scratch. Unless
`GRUNTLED_STATE_DIR` is set, the CLI keeps its blocks in `.gruntled/blocked` of the working directory. So they stay with the
unsaved state that they are about, also in a mounted repo, and a block in one checkout doesn't affect another repo of the same user.
They aren't in `.terragrunt-cache`, because users delete that. `.gruntled` has a `.gitignore` with `*`, so git doesn't see it, and
nothing in it looks like a unit to Terragrunt. The image doesn't set `GRUNTLED_STATE_DIR`: with `/data/state`, a block of
`docker run --rm` would be gone with the container. Only the owner can read run directories (0700) and their files (0600).

Scratch files are deleted after success, failure and an interrupt (SIGINT, SIGTERM, SIGHUP or SIGQUIT). Nothing can delete them after
SIGKILL or a power cut. Memory-backed scratch limits that to the life of the container, and the next server deletes those of
its PR plans and drift checks. Of its applies it deletes everything but the log, which can have the only copy of a state, unless something
of the killed server is still applying. Terragrunt can outlive a killed server only outside a container of its own, see "Deployment". What it still
writes after the cleanup is deleted with the next one, before or after the next plan, drift check or apply. But on a laptop the plan JSON stays on disk until someone deletes it. Terragrunt's environment has
credentials, so an apply doesn't write it there, see section 5.

Mount only `/data/results` into the UI container, read-only, and `/data/requests` if its button for retries is wanted. Both containers use the same user, because only the owner can read
the results. If an init container or a volume subpath is used for the mount, the directories must exist before the UI starts.

The server deletes old runs after each poll, once their period in section 10 is over. The period counts from the end of the run, or
from its start if nobody knows when it ended, and a run is gone for readers all at once. Deleting needs no free space, so it also
works on a full volume. These always stay:

- The last run of each kind with each outcome, such as the last apply that failed and the last one that was applied. So the one that
  is running stays, a damaged run never replaces a good one, and no metric about last runs changes because of a deletion.
- The run that the server is running, whatever the clock says.
- A run after which a state may not have been saved, and one that found an `errored.tfstate` of another run. Its log can have the only
  copy of a state, or say where that is. `run.json` has `state_unsaved: true` then. The blocks themselves can't tell, because the CLI
  keeps its own somewhere else. These runs stay after `gruntled unblock` too, and the user can delete them then.
- An apply that never said how it ended. `gruntled apply` may be running it on the same results directory, and it doesn't take the
  server's lock. If its period is over, the log says that such applies are kept. The server gives its own an end when it starts, see
  "Crash recovery" in section 9.
- A run that can't be read at the moment, or that another version of gruntled wrote, because it may be the last good one. If its
  period is over, the log says that such runs are kept. A run is damaged, and can be deleted, only if `run.json` or `summary.json`
  is missing, isn't JSON or contradicts something.
- For each open PR, its last run and the plan of its newest commit. Without that plan, the commit would be planned again. It is
  also the only one that can still have to be posted, so nothing unposted gets lost while its PR is open. The plan that the PR's
  comment links to stays too, which is an older one until the newest commit has a result. A run that only says that gruntled gave
  up counts as a plan here.
- Every run of a PR while GitHub can't list the open ones. Other runs are still deleted then.
- Every run of an open PR if one that could be the plan of its newest commit can't be read.

A PR counts as closed here only once the lists of the last 3 polls that worked lack it, and a server that has just started waits for
3 lists too. GitHub sends long lists in pages, and a PR that closes between two of them can shift another one out of the list.

Links are never followed out of the results directory. If `runs` itself is such a link, nothing is deleted, and the log says so after
the first poll. Files that can't be deleted are tried again after every poll. The log names each of these problems once, and again only
after it has gone away, whatever happens to the others. While GitHub or the directory is unavailable, a problem that can't be checked
doesn't count as gone. All files that can't be deleted are one problem, and so are all runs of another
version. A damaged plan that keeps a PR from being planned is a problem for each PR.
The CLI never deletes finished runs.

The server stops with an error if the work directory has a `repo.git`, `plan`, `apply` or `last-problem.txt`, but no file `.gruntled`,
because it would delete someone else's files. A directory of that name is where the CLI keeps its blocks, so it doesn't count. The
cleanup of old runs only touches `runs` in the results directory, never a state directory, a block or an unsaved state.

### Deployment

The app needs environment variables, a secrets directory, a persistent volume and a memory-backed scratch directory. [deployment.md](deployment.md) says how
to use the examples for both, which plan only.

| Need | Docker Compose | Kubernetes |
|---|---|---|
| Two containers | Two services | One pod, two containers |
| Persistent volume | Named volume. A bind mount works on Linux, but not for `/data/state` in Docker Desktop | PVC |
| Scratch | `tmpfs` | Memory `emptyDir` |
| Secrets | Read-only directory mount | Secret mounted as a directory, such as one from an ExternalSecret |
| Single instance | Fixed container name | One replica, `Recreate` |
| Time to shut down | `stop_grace_period: 16m` | `terminationGracePeriodSeconds: 960` |
| Restart after a crash | `restart: unless-stopped` | Default |
| Health checks | `gruntled health serve` and `gruntled health ui` as `--health-cmd` or `healthcheck` | The same commands as exec probes, or HTTP probes of `/healthz` |
| UI access | Published on `127.0.0.1`, or behind a proxy with login | `kubectl port-forward`, or OIDC at the ingress plus a NetworkPolicy |

The runner also takes an exclusive lock on the file `runner.lock` in `/data/state` at startup, before it touches anything
else, and exits with an error if another runner holds it or the file can't be locked. The kernel holds the lock (`flock`) and
releases it when the runner ends, even after SIGKILL. So containers that can't see each other's processes still notice each
other, and a runner that was killed never blocks the next one. The file itself stays and means nothing.

The lock is only as good as the file system:

- It works on a named volume, and on a bind mount on Linux.
- It doesn't work on a bind mount in Docker Desktop. Its file system there, `fakeowner`, says that the lock was granted, but
  grants it to other containers as well. The runner recognises that file system, and also any other on which it can lock the
  same file twice itself. It then exits and asks for a named volume. Only `/data/state` needs one, so results can stay in a
  directory of the host.
- Between hosts, it depends on whether the file system passes `flock` on, as NFS usually does. The runner can't check that.

Only `/data/state` is locked, but two runners must not share a results, work or cache directory either, because they would
overwrite each other's files or take each other's results for their own. So give each runner its own volume.

In a container of its own, a runner that is killed takes the tools it started with it. If it shares a PID namespace with
other containers, or runs outside one, Terragrunt and OpenTofu can go on after SIGKILL while the next runner already starts.

The image has no health check of its own, because the CLI uses it too, and a run on its own answers no requests. `gruntled health`
needs no other program in the image. It asks the server or UI in its own container, at the address in `GRUNTLED_METRICS_ADDRESS` or
`GRUNTLED_UI_ADDRESS`. What the answers mean is in section 11.

### Releases

Every night, `.github/workflows/tag.yml` tags `main` if it has anything to release. The commit messages since the last tag decide the
version: `fix` raises the patch version, `feat` the minor one, and a breaking change the major one. Other types release nothing. It can
also be started by hand.

Pushing a tag such as `v0.1.0` publishes the items below. Only tags of the form `vX.Y.Z` publish anything.

- `ghcr.io/mirceanton/gruntled:v0.1.0`, for `linux/amd64` and `linux/arm64`. There is no `latest` tag.
- A GitHub release with binaries for Linux on both architectures and for macOS on `amd64`, and their checksums. They need Terragrunt
  and OpenTofu on `PATH`.

[GoReleaser](https://goreleaser.com) builds and publishes all of it, as `.goreleaser.yaml` says. The image contains the same binary as
the GitHub release. Pull requests that change what is released run GoReleaser without publishing.

The release itself runs no tests. The level 1 tests run on a machine of each architecture, on pull requests that change code and
again on `main`, but nothing stops a tag on a commit that failed them.

GitHub releases are immutable, so a published version keeps its tag and its binaries. That doesn't cover the image in the registry:
running the workflow of a published release again would replace it. If a release fails before the GitHub release is published, it can
be run again.

### Main packages

| Package | Responsibility |
|---|---|
| `terragrunt` | Runs commands, reads the report, plan JSON and dependency graph |
| `process` | Runs commands so that nothing they start outlives them |
| `block` | Keeps the records of applies whose state may not be saved |
| `disk` | Says how much space is left, reserves some, and deletes directories even if they are read-only |
| `clock` | Tells how long ago something was, even if the system's clock is changed |
| `cron` | Reads cron schedules and says when they come next |
| `publicurl` | Checks `PUBLIC_URL`, the same way for `serve` and `ui` |
| `reason` | Keeps the public reason of an error apart from its private details |
| `git` | Reads the commit that is checked out, fetches commits and checks out merges |
| `result` | Classifies units, counts changes, sets the risk level, builds the public summary |
| `store` | Writes, reads and prunes run directories, and owns their layout. It decides whether a saved run can be believed |
| `run` | Carries out a run: scratch files, Terragrunt, classification, saving and the run's status. Retries applies and blocks them |
| `forge` | Interface plus the GitHub implementation |
| `queue` | Ordering, replacement, cancelling and shutdown |
| `server`, `ui` | Polling, schedules, retries, metrics and the volume's lock; read-only web pages |
| `health` | Asks a server or UI on the same machine whether it is healthy |

All GitHub access goes through the `forge` package, including git fetches, because they need the App's token. It accepts results only as the `PublicSummary` type. That type has no field for error text, resource names or plan contents, so private data can't be passed to GitHub by mistake.

The interface grows with the features that need it. In full:

```go
type Forge interface {
    ListPullRequests(ctx context.Context) ([]PullRequest, error)
    BranchHead(ctx context.Context, branch string) (commit string, err error)
    Fetch(ctx context.Context, dir, branch, commit string) error
    // posted is false if there was nothing to post, see section 7.
    SetCheck(ctx context.Context, commit string, s PublicSummary) (posted bool, err error)
    UpsertComment(ctx context.Context, s PublicSummary) (posted bool, err error)
    UpsertDriftIssue(ctx context.Context, s PublicSummary) error
    CloseDriftIssue(ctx context.Context) error
    RetryComments(ctx context.Context, since time.Time) (found []RetryComment, newest time.Time, err error)
    CanPush(ctx context.Context, user string) (bool, error)
}
```

## 5. Run lifecycle

### Triggers

| Event | Action |
|---|---|
| New commit on a same-repo PR, infrastructure files changed | Queue a plan |
| New commit on a same-repo PR, no infrastructure files changed | Post a passing check: "No infrastructure changes" |
| PR that targets another branch | No plan and no check, because merging it changes nothing that is applied. A comment from when it targeted `main` says so from then on. The PR is planned once it targets `main` |
| Fork PR | Post a neutral check: "Not planned" |
| Somebody asks for another plan in the UI or with the comment `/gruntled-retry` | Queue a plan of the same commit, see "Retries of plans" |
| `main` moved, infrastructure files changed since the last successful apply | Queue an apply |
| Apply schedule | Queue an apply of `main`, even if nothing has changed |
| Drift schedule | Queue a drift check |

**Infrastructure files** are those that `INFRA_PATHS` names, everything in the working directory and every `.gitattributes`,
which can change how other files are checked out. If one of them is a symbolic link, what it leads to counts as well, through
any further links. If git can't tell where a link leads, for example because its target is longer than 4,096 bytes or
contains a NUL, every file counts. `INFRA_PATHS` has to name everything else in the repo that units read, such as shared
modules, because a PR that changes only other files passes without a plan. The check says so. In `INFRA_PATHS`, a backslash makes the
character after it literal, which can't be a comma or a slash.

A PR is compared locally: current `main` with `main` after merging the PR. The PR's own list of files isn't enough, because
a merge applies its changes to files that `main` has renamed since. GitHub's API also leaves out files after the first 300.
So the server only knows whether a PR needs a plan once it has fetched the commit. That happens when the PR has its turn in
the queue. If the comparison fails or takes longer than `RUN_TIMEOUT`, the PR isn't taken for one without infrastructure
changes.

Like a plan, "No infrastructure changes" is decided once per commit, against `main` as it is then. It isn't decided again when
`main` moves, for example to use a directory that the PR changes.

After each successful apply, every open PR is planned again, because the real resources have changed. "No infrastructure changes"
and merge conflicts are worked out again as well. Each answer remembers which apply came before it, so this also happens after a
restart. The new plan is a run of its own with its own check, and the comment is updated. Commits that gruntled gave up on, and plans
after which a state may not be saved, aren't planned again then. An apply that fails causes no new plans.

A PR can be made to need endless time or memory. So git's output about its files is read piece by piece, and only up to 32 MiB.
Above that, the PR counts as changing infrastructure, and units that it removes may not be named. Large link targets are never
read. The paths that links lead through may take up about 64 MiB, and above that the PR counts as changing infrastructure too. All of this ends with the time limit, the PR or the server.

A fork's commits are never fetched, so its check says "Not planned" whatever it changes. A check belongs to a commit, not to
a PR. So a fork PR gets no check of its own if its newest commit is also that of an open same-repo PR, or if the App already
posted another `gruntled plan` check on it. It could hide a failure, even one of a PR that is closed by now.

Comparing `main` with the *last successful apply*, not the previous commit, means a missed poll or failed apply is never skipped.
That isn't enough after an apply that failed: if the next commit reverts everything, it equals the last successful apply, but the
failed one may have changed something. So once an apply has started without success, the next commit is applied whatever it changes.
The same goes if the last applied commit is gone because someone replaced the history of `main`.

**Schedules.** `APPLY_SCHEDULE` and `DRIFT_SCHEDULE` are set separately, and both are off by default. They have the five fields of cron:
minute, hour, day of the month, month and day of the week. Lists, ranges, steps and English names such as `mon` work. If both days are
given, either is enough. Times are in the zone that `TZ` names, or UTC. Polls start what is due, so a run can start one poll
interval late.

- A time that passes while no server is running is skipped. The next one counts.
- A time that passes while the server is busy or GitHub is unavailable is kept. If several pass until then, they count as one. So at most
  one apply and one drift check wait, and the apply goes first.
- A server that finishes an apply before it stops is busy too. It keeps the times that pass until the apply has ended, and the next server does the work.
- What is due is saved in `last-applied.json` when its time comes, without waiting for a poll or GitHub, so a restart doesn't lose it.
- A time that passes during a run of the same kind counts too: the run began before it, so there is another one afterwards.
- If a schedule is turned off, the next start forgets what it had asked for.
- If `TZ` isn't a known time zone, `serve` and `ui` refuse to start, because everything would be in UTC otherwise.
- When clocks go forward, a time that doesn't exist that day comes right after the gap. When they go back, a time that exists twice comes once.
- If the clock is set back by more than 5 minutes, the next time is worked out again.
- **Limit:** a machine that starts with a clock far in the past works out the next time from that. When the clock is corrected, that time has
  passed, so a scheduled apply can start right away.
- While applies are blocked, a scheduled apply waits and starts after `gruntled unblock`. It posts no check meanwhile, because
  the commit may be applied already.
- Section 9 says which commits a schedule never applies again.

**Retries of plans.** A plan can fail for a reason that has nothing to do with the commit, such as a provider's API that doesn't answer. So
somebody can ask for another plan of the same commit, whatever the last one found. It is a run of its own with its own check, and it is merged into
the current `main`. There are two ways to ask:

- **The button "Retry"** on the page of a run. The UI creates an empty file in `REQUESTS_DIR` that is named after the run, and the server looks
  there every 2 seconds. So the UI still needs no connection to the server, and the server's port still answers only to GET.
- **A comment** on the PR whose first line is `/gruntled-retry`. Polls find it. One request per poll lists the new comments of the whole repo, and
  only while an open PR has a finished plan. Anyone can comment on a public repo, so GitHub is asked whether the author can push to
  it. Everyone who can may start a plan anyway. Other comments are ignored, and the log says so without a name.

The rules are the same for both:

- Only the plan that is the answer to an open PR's newest commit can be retried. Anything else that is asked for is dropped, because that commit waits for a plan or is
  being planned already, or needs none. A comment counts only if it was written after that plan ended, and only once. So it isn't lost while the server is
  down, and an edit of an older comment does nothing.
- `pull-requests.json` names the run that doesn't count any more, so a restart forgets nothing. Until the new plan has a result, GitHub shows the old one.
- The commit has all its attempts again, also if gruntled had given up on it or the plan had reached the time limit.
- A commit that may have left an unsaved state is never planned again, not even then.
- **Limit:** if the server's clock is ahead of GitHub's, a comment right after the end of a plan can look older than that end. Then it does nothing, and a second one helps.

### Queue

- Order: applies, then PR plans, then drift checks.
- Each PR has at most one queued plan, always for its newest commit.
- At most one apply is queued, always for the newest `main`. An apply that waits to be tried again isn't in the queue, so plans and
  other work go on meanwhile. The poll after its wait queues it.
- A running apply is never cancelled by new work, and neither is a drift check. A running plan is cancelled if its PR gets a
  new commit, is closed or targets another branch.
- A PR that gets a new commit keeps its place in the queue while its plan waits. If its plan was already running, the PR had
  its turn, so the new plan goes behind the other PRs. Otherwise many commits in a row would keep them waiting.

Polling goes on while something runs, because that is how the server notices that a plan is outdated. As long as listing PRs
works, it keeps to the normal interval, whatever else fails. Only when a list finds GitHub unavailable do the waits between
polls double, up to 15 minutes, until a list works again. Meanwhile, nothing is cancelled.

A cancelled plan posts nothing and doesn't count as a failed attempt. It stops like after an interrupt: its scratch files,
downloads and processes are gone before the next run starts. Its run stays on disk as `interrupted`, so the commit is planned
again if it becomes the PR's newest one again.

When a plan ends with a result, the server polls right away instead of waiting for the interval. If that poll fails, the next
one comes when it would have come anyway. A plan that was cancelled, or an attempt without a result, causes no extra poll: the
poll that cancelled a plan has already queued what follows, and an attempt that failed has to wait.

The check and the comment are posted separately. If one fails, only that one is tried again. What was posted is on disk, so a
restart repeats nothing: the run says whether its check was posted, and `pull-requests.json` has the rest, which no run can
hold. That is what each open PR's comment shows, the checks of PRs without a run, and which commits change no infrastructure
files, with the settings for which that is true: the branch, the working directory and `INFRA_PATHS`. With other settings, the
commit is compared again. If that file is lost or can't be read, checks and comments are posted again in place, and every
commit has its 5 attempts again. The server's log says so, and a file that can't be read is kept as
`pull-requests.json.damaged`. It also says which PRs have no comment, so that the server looks for one only once.

Results are posted one after another next to polling, so a slow GitHub doesn't delay cancelling. The PRs are listed again
before each post, and a result whose commit is no longer the PR's newest isn't posted. A commit that is pushed during the
post itself can't be noticed any more.

A download or post that fails is tried again on its own. The waits belong to the plan, the check or the comment of one commit
of one PR. They start at the poll interval and double, up to 15 minutes. They don't hold up other PRs: a result that hasn't
failed goes before those that have, so at most it waits for the request that is under way. Answers to forks go last and
need no list of their own, because anyone can open many such PRs and what they say doesn't become outdated. If GitHub is
unavailable for one, the rest of them wait for the next poll.

A download uses the queue, so one that hangs blocks it until its limit, see "Plan" below. If listing the PRs fails while
results are being posted, posting stops and the next poll that works finds them again. So once the queued plans have failed
to download, an outage leaves only polls, less and less often. The waits are kept in memory, but the results are on disk, so
a restart loses none and tries them right away. The waits between attempts to plan a commit are on disk too, see "Attempts".

**Time limit.** An attempt that takes longer than `RUN_TIMEOUT` is stopped, so nothing blocks the queue forever. For a plan:

- If Terragrunt was running, the run is recorded as `failed`, not `interrupted`, because an interrupted plan is repeated and
  this one would only take as long again. The check fails like that of any run without units ("The run failed"), and only the
  private log and the server's log name the time limit. The commit isn't planned again, unless somebody asks for it. A new commit starts another plan.
- If the commit was still being fetched, compared or checked out, it counts as one of its 5 attempts, see "Attempts".
- The attempt starts when the commit is about to be fetched. Before that, the server cleans up and checks itself. Each of the
  two has the same limit for itself, and if it takes longer, no PR is to blame and the next poll tries again.
- An apply that reaches the limit is stopped as described in "Shutdown", its run has `failed`, and the commit isn't applied again. Another
  attempt would take as long, and create again whatever this one was stopped at. So the limit has to be longer than the longest apply,
  including the plan before it.
- Once an apply has reached the limit, nothing that happens while it ends changes that, such as a signal, an interrupt or too little space. The server
  notes the limit in `last-applied.json` right away, so the next one knows about it even after a crash. If that fails, it tries again every second
  until the apply has ended. The one exception is a server that is killed before it could write that. The next one then treats the attempt like any
  other that was killed. If it is also uncertain whether a state was lost, that comes first.
- If the repo has hooks, an apply that reached the limit counts as one that may have lost a state, like one that had to be interrupted. See "Crash
  recovery".
- If the plan failed before the limit, the server's check whether it is to blame itself gets the same limit again. Otherwise
  the check could be cut short, and the server would blame itself.

### Plan

1. Compare current `main` with the PR merged into it. If no infrastructure file differs, stop here, see "Triggers".
   Otherwise, check out the PR **merged into current `main`**, because that is what will be applied. A merge conflict fails
   the check, whichever files it concerns. The server checks itself and reads the secrets before this, see below. If that
   fails, it still compares each commit once, because a PR without infrastructure changes needs neither. That has the time
   limit for itself, and is tried again after growing waits if it fails.
   The merge commit exists only locally, so runs and checks name the PR's own commit.
2. Read the secret files and build the child environment.
3. Run:

   ```
   terragrunt run --all --no-filters-file --tf-path /scratch/<id>/bin/tofu \
     --download-dir <working directory>/.terragrunt-cache/gruntled-<random> \
     --out-dir /scratch/<id>/plans --json-out-dir /scratch/<id>/json \
     --report-file /scratch/<id>/report.json --report-format json \
     -- plan -lock=false
   ```

4. Read the units and the dependency graph with `terragrunt find`. The run generates the units of stacks, so an earlier
   `find` would miss them.
5. Classify each unit and count its changes.
6. Save `tofu show -no-color` output for each unit in the private bundle. Run `tofu` itself, because `terragrunt show`
   refuses a plan made with mock outputs. It runs in a directory in scratch that has links to the unit's directories, because
   OpenTofu needs those of the modules. It doesn't read the unit's code, so plan encryption must be set through
   `TF_ENCRYPTION`. If the plan of a unit that succeeded can't be shown, the unit is `unknown`.
   A unit whose plan isn't full is `unknown` too, see below. So is one whose readable plan is too long to be saved, see
   "Private bundle" in section 6, because nobody could review it.
7. Delete `/scratch/<id>` and the download directory, including after a failure.
8. Write `summary.json`, then update the check and comment.

A commit is planned once, unless something is applied or somebody asks for a retry. The run records on disk say which commits are done, so a restart repeats nothing except a plan
that was cancelled or interrupted.

A plan can also fail because of the server. The two are told apart without looking at error texts, because a PR controls
some of them:

- **Before each plan**, the server checks itself with nothing from the PR: it writes to its directories, looks for at least
  1 MiB of free space on each volume and runs the tools. It also looks for Terragrunt secrets that keep every plan from
  being full, such as `TF_CLI_ARGS_plan` with `-target`, or `TG_CONFIG` with another file name. If any of this fails, no
  run is recorded and the next poll tries again, for as long as it takes. The same goes for secrets that can't be read.
- **When a checkout fails**, git's exit code says whether it, or a process it started, was killed. Otherwise the server
  looks for damage in its clone, checks out `main` alone and compares the size of the PR's files with the free space. If
  all of that is fine, the PR is to blame, for example because of a file name that is too long.
  If `main` alone fails, no PR is to blame, so the commit is tried again for as long as it takes. A volume without enough
  space for `main` is different, see the next point.
- **When a volume runs out of space** before Terragrunt runs, the PR's commits may be what fills it, even if only `main`
  doesn't fit next to them. So the server deletes the clone and the checkout, then downloads and checks out `main` alone. If
  that works, the attempt counts. If not, the volume is too small for any plan, and no PR is to blame.
- **When the clone is damaged**, it is deleted and the next attempt downloads it again. Usually a disk or a crash is to blame, so this
  doesn't count the first time for a commit. If it happens again with that commit, it does.
- **When a plan doesn't cover every unit**, the server may be to blame if Terragrunt was killed, a volume ran out of space
  during the plan, or the server's check of itself fails now. The same goes if git can't list the checkout's submodules or
  `gruntled` can't be put in place of OpenTofu, because nothing from the PR has run by then. If not, the PR is to blame,
  for example because of a `.terragrunt-excludes` file.
- If the PR is to blame, the run fails and is posted, and isn't repeated.
- If the server may be to blame, no run is recorded and the commit is tried again. A PR can cause these problems too, for
  example with a huge file, so it counts as one of the commit's attempts.
- None of this may ever delete an apply that has started, or a plan that left an unsaved state. The record and that state stay, whatever
  is to blame.

If OpenTofu is killed but Terragrunt isn't, Terragrunt reports a failed unit, and that is the PR's failure.

A fetch stops when nothing arrives for 30 seconds, and in any case after 5 minutes. Before each fetch, the server removes
what a git that was killed left in its clone, such as lock files. After a failure it replaces a clone that is damaged.

**When a download fails**, git doesn't say reliably why: if the kernel kills a part of it for its memory, that looks like a
connection that broke. So the server downloads `main` alone, including one commit into an empty repo, because nothing is sent
for a branch that is up to date. If that works, the commit may be to blame, and the attempt counts. If it fails too, GitHub or
the server is to blame, and the attempt doesn't count. Rejected credentials and a commit that GitHub doesn't have (yet) never
count. If an outage ends between the two downloads, an attempt counts by mistake. If one starts there, an attempt that should
count doesn't. Both are accepted, because the next attempt decides again.

**When memory runs out**, Linux kills the process that uses most. If anything needs memory before that of the first is free, it
kills the next one. git needs a lot for a large file and starts only small helpers, so the next one was `gruntled` itself. With it
the container ends, and nothing is planned or applied until something restarts it. So `gruntled` raises the `oom_score_adj` of its
own git commands, and with it that of their helpers, which makes the kernel kill them first. All of them can be repeated.

This isn't done for anything else:

- **Applies:** OpenTofu, its providers and Terragrunt keep their score, because killing OpenTofu can cost a state. Raising git's can only
  make it less likely that they are killed.
- **Plans:** OpenTofu, its providers and Terragrunt each need more than `gruntled`, so the kernel kills them first anyway. A hook in a
  plan can also apply something.

The container still needs a restart policy, because nothing guarantees that `gruntled` survives.

#### Cleaning up

What one PR leaves on a volume must not keep the others from being planned. So before the server checks itself for a plan, after
each plan, and during an attempt that made a volume run out of space, it deletes what earlier plans left. That includes attempts that
only compare a commit because the server can't plan. This is never charged to a PR.
It stops when the plan is cancelled, and goes on later where it stopped.

| What a PR can leave | What happens to it |
|---|---|
| The plan checkout, with downloads and whatever a hook wrote there | Deleted, except for unsaved states. Those are moved to `unsaved-state` first and block applies, see section 9 |
| Part of a download, and other files of a git that was killed | Deleted before the next fetch, or with the whole clone |
| Its commits in the clone | The clone is deleted if its volume has less than 1 MiB left or an attempt ran out of space, and earlier for an apply, see "Apply". The next fetch creates it again |
| Scratch files of a server that was killed | Deleted if the run is in this server's results, except the log of an apply. Others can use the same directory |
| Providers in `/data/cache` | Kept, because all plans share them. The operator has to delete them if they fill the volume, which is safe while nothing runs |
| Saved runs in `/data/results` | Deleted only once their period is over, see section 4. The operator has to give the volume enough space for them |
| Files that a hook writes anywhere else | Not known to gruntled, so they are the operator's job |

It never deletes a block, what OpenTofu printed for one, or an unsaved state.

#### Attempts

A commit gets at most 5 attempts, so no PR can block the queue or crash the server forever. The number is in
`pull-requests.json`, which is written before anything of the commit is fetched, compared or checked out, and again when the
attempt ends. If that can't be written, the attempt doesn't start, and the server's log says so.

| How an attempt ends | Counts |
|---|---|
| The server may be to blame, but the PR could be too, see above | Yes |
| The commit can't be downloaded, but `main` can | Yes |
| A volume ran out of space, but `main` alone fits | Yes |
| The clone was damaged, again with this commit | Yes |
| Never: the server crashed, was killed or ran out of memory | Yes |
| The PR can't be to blame: the server can't plan anything, GitHub is unavailable, or `main` can't be checked out or doesn't fit on its own | No |
| The clone was damaged, for the first time with this commit | No |
| A hook left an unsaved state, or may have | It is the last one, whoever is to blame and also if it was cancelled, see below |
| Cancelled, or stopped with the server, even if that happens while the server works out who is to blame | No |

- The waits between attempts start at the poll interval and double, up to 15 minutes. After a crash, the wait starts with
  the next server, and the commit goes behind all other PRs. So those get their plans between two crashes.
- After the last attempt, a failed run is saved. The check and the comment only say that gruntled gave up after 5 attempts.
  Saving and posting that needs nothing from the commit, and it is only tried again if somebody asks for it, also after a restart.
- After an attempt that left an unsaved state, or may have, Terragrunt never runs for that commit again, because it could create the
  same resources once more. `pull-requests.json` says so before the run is saved. If a volume is full, the server first moves the states and
  deletes the checkout and the clone, and then saves that, the log and the run. If the run still can't be saved, the server only tries again to
  save and post a failed one. The check says that a state may not have been saved, but no details. If the server was killed during the plan,
  the next one finds out from the files that it moves. It can forget this only if it can't write to the state directory even after the
  cleanup and is then restarted.
- A new commit starts again at 0, and so does a PR that was closed when a poll saw it. The attempts of one PR never affect another.
- Only the attempts of a PR's last planned commit are known. So going back to an earlier commit after another one was planned
  starts again at 0 too.
- A crash says nothing about its reason. So 5 power cuts during the plans of one commit look like a commit that crashes the server.

#### Full coverage

Every run covers every unit, from its current sources, and every unit's plan covers all of it. This holds for plans and drift
checks alike, because Terragrunt and OpenTofu say nothing about what they left out.

**Units.** Terragrunt can leave units out of both its report and `terragrunt find`, so nothing looks missing.

| Setting | What happens |
|---|---|
| `TG_*` and `TERRAGRUNT_*` variables that select units, such as `TG_FILTER`, `TG_QUEUE_EXCLUDE_DIR` or `TG_WORKING_DIR`, including deprecated and hidden ones | Not passed to Terragrunt |
| `TG_NO_STACK_GENERATE`, which hides the units of a stack | Not passed to Terragrunt |
| A `.terragrunt-filters` file | Ignored, through `--no-filters-file` |
| A `.terragrunt-excludes` file in the working directory | The run stops with an error, because `find` can't ignore it |
| An `exclude` block that applies to plans | The report says `excluded`, so the unit is `unknown` |
| `TG_CONFIG` with another name for unit files | The run stops with an error, because `gruntled` doesn't look for such units |
| A unit or stack file that `gruntled` doesn't support: `terragrunt.hcl.json`, `terragrunt.stack.hcl.json`, or a name with upper case letters | The directory is `unknown`. Terragrunt runs `terragrunt.hcl.json` since version 1.2.3, but the stand-in refuses to apply it |
| A link to a directory with unit or stack files, at any depth and through any further links | `unknown`, even with Terragrunt's `symlinks` experiment |
| A link that can't be followed, or that leads to more than 100,000 files | `unknown` |
| A submodule that isn't checked out, in the working directory or behind a link, including nested ones | `unknown` |
| A working directory in such a submodule | The run stops with an error |
| A stack that generates a directory without a unit or stack file, which `no_validation` allows | The directory is `unknown` |
| Anything else | The unit or stack is `unknown`: `gruntled` looks for their files itself and compares |

The private error text of each `unknown` says why. The name of a link is published only if it leads to a unit or a stack
itself. Otherwise the directory that contains the link is `unknown`, even if it is a unit with a valid plan, and only the
private error text names the link. Other paths don't appear in public errors either. Links to directories without unit or
stack files, such as shared modules, have no effect. Like Terragrunt, `gruntled` doesn't look inside `.git`, `.terraform` and
`.terragrunt-cache`. It finds submodules in Git's index. If Git can't read a repo that has a `.gitmodules` file, the run
stops with an error. Files that a sparse checkout leaves out aren't noticed.

The server doesn't fetch submodules. So if a repo has one in the working directory, it is always `unknown` and no plan of that
repo is complete.

A unit in the working directory itself is named after that directory, as in Terragrunt's report.

**Sources.** An old copy of a module hides changes to it. So each run uses a new download directory, which also holds the modules
that OpenTofu installs, and Terragrunt copies the sources of stacks again in every run. `TG_SOURCE`, `TG_SOURCE_MAP`,
`TG_CAS_OFFLINE`, `TG_CAS_PROBE_TTL`, their `TERRAGRUNT_*` names and `TF_DATA_DIR` aren't passed on, because they replace
sources or keep old ones. Existing caches aren't used or changed, so state that is only in a cache isn't found.

**Plans.** A plan is full when OpenTofu refreshed and compared everything in the unit. Neither plan JSON nor `tofu show` says
whether that is so. The saved plan records targets but not `-refresh=false`, and it can be encrypted. So `--tf-path` makes
Terragrunt run `gruntled` in place of OpenTofu. It checks the arguments of each `plan`, including `TF_CLI_ARGS`,
`TF_CLI_ARGS_plan` and those from `extra_arguments`, records the result in scratch and then becomes the real `tofu`. A record
is written to a temporary name and then renamed, and a success is a word of its own. So a full scratch volume never leaves
something behind that looks like a success. The records of an apply work the same way.

| Arguments | Plan |
|---|---|
| `-target`, `-target-file`, `-exclude`, `-exclude-file`, `-refresh=false`, `-refresh-only`, `-destroy`, `-state` | Not full, even if a later argument undoes it |
| Any other argument of OpenTofu's `plan`, such as `-parallelism` or `-var` | Full |
| One that `gruntled` doesn't recognise, or no record at all, for example because of an `engine` block | Not known to be full |

A unit that succeeded without a plan known to be full is `unknown`, and its private error text names the argument. The real
`tofu` is always the one on the `PATH`, so `TG_TF_PATH` and `terraform_binary` have no effect. It must be OpenTofu itself. The
arguments are checked before it starts, so a version manager's shim or a wrapper script could add `-target` unnoticed.
`gruntled` can't detect that. It only refuses to run when `tofu` is `gruntled` itself, which would never end.

**Applies.** The same rules hold for an apply, and it looks for units again: a unit that was only planned is `unknown`, and one
that only the apply found counts too, without planned counts. The stand-in for OpenTofu checks the arguments of each `apply` as
well, including `TF_CLI_ARGS_apply`. It refuses to start an apply that isn't safe and full, so nothing changes and the unit has
failed:

| Refused | Why |
|---|---|
| Any argument that makes a plan not full, and any it doesn't recognise | The rest of the unit wouldn't be applied, or `-destroy` would destroy it |
| A saved plan | It may contain a mock value |
| A unit without a `terragrunt.hcl`, such as one with a `terragrunt.hcl.json` | Its plan is never shown |
| `-lock=false` and `-state-out` | Another apply could run at the same time, or miss the state |
| State in Terragrunt's cache, because the unit has no backend or a `local` one that saves there. The selected workspace counts too, whether a variable or a hook selected it | The cache is new in every run, so the next apply would create everything again |
| State in memory, from the `inmem` backend | It is gone when OpenTofu ends |
| A block or an `errored.tfstate` anywhere in the working directory, see section 9 | Another apply, also one of the same run, may have lost a state in the meantime |
| Less than 16 MiB free in the checkout, the state directory or scratch | An unsaved state must fit somewhere |
| A mock value in the outputs of a dependency, see below | It would end up in the state and in real resources |

`TG_OUT_DIR`, `TG_JSON_OUT_DIR`, `TG_NO_DEPENDENCY_OUTPUTS` and `TG_SOURCE_UPDATE` aren't passed on to an apply, because they make
it use saved plans or mock values, or delete state. Neither are `TG_QUEUE_IGNORE_ERRORS` and `TG_QUEUE_IGNORE_DAG_ORDER`, which
apply units after a failed dependency or before it.

**Mock values.** Right before a unit's apply, when its dependencies are done, the stand-in runs `terragrunt render --json` for the
unit to get its `dependency` blocks, with includes merged. The result goes to a file in scratch that is deleted right away,
because the output of `run_cmd` would be mixed with it otherwise. The stand-in leaves out the blocks whose
`mock_outputs_allowed_terraform_commands` forbid mocks for `apply`. It puts the others into a temporary configuration, renders that
once with the mocks and once without, and refuses the unit if the outputs differ. So Terragrunt itself decides what its merge
strategies and settings do. The error text names the dependency and the missing outputs, but no values. If a render fails, the
unit is refused as well. `TG_NO_DEPENDENCY_FETCH_OUTPUT_FROM_STATE` is set for the apply, so that both read outputs the same way. The provider cache server is off for the
render, because its port can be fixed and the apply already uses it.

The render needs the environment that Terragrunt was started with, but the stand-in's has the inputs and credentials of its
unit. So Terragrunt gets a second copy of each variable, called `GRUNTLED_APPLY_ENV_<n>`. OpenTofu that Terragrunt runs for a
unit doesn't get the copies. Hooks do, and so does OpenTofu that a hook runs, with its providers and provisioners. The copies
double the size of the environment, so one that is just small enough for a plan can be too large for an apply, which then fails
before it changes anything. On Linux, a variable and its value must stay about 30 bytes below 128 KiB, and by default all of them
together below about 1 MiB. On macOS it is about half of that.

Blocks that the unit's `locals` read with `read_terragrunt_config` are checked in the same way. They are already evaluated, but for
the command `render`, and their outputs don't say which of them are mocks. If their `config_path` is relative, nothing says to
which file. So the stand-in gets the files that the unit reads from `terragrunt find --reading` and evaluates the block relative
to each of them. Those whose outputs aren't the ones that Terragrunt found don't count. If none is left, the unit is refused.

Terragrunt renders such a block as an object that always has the same ten keys, such as `name`, `outputs` and `skip`, even if they
are null. The stand-in finds it by those, under whatever name `locals` keep it, as long as no key is missing. An object that lacks
one of them is taken for an ordinary setting, even if it has a `config_path` and `mock_outputs`. It could also be a changed copy
of a block, see the limits below. Only an object that someone writes with all ten, a name and the right types can't be told from
a block, so it is checked like one and can be refused.

A block with an `expansion` has other keys and no outputs, but the `inputs` of its configuration can have some of its mocks. The
stand-in finds it only if `locals` keep the whole configuration with all of its keys, see the limits below. If they keep nothing but
the block, no mock can get through.

A project keeps working if its real outputs exist, even if it never sets `mock_outputs_allowed_terraform_commands`. Leaving
`apply` out of that list avoids the refusal, except for a block with `enabled = false`, where Terragrunt ignores the list. Such a block must be enabled or lose its mocks. The check
looks at what Terragrunt fills in, not at what the unit does with it, so it also refuses these:

- A unit that never uses the mock that was filled in, for example of a disabled dependency.
- An `expansion` block with mocks that are allowed for `apply`, because Terragrunt renders it without evaluating it.

It can't see these:

- Mocks of a configuration that is read with `read_terragrunt_config` anywhere but in the unit's own `locals`.
- Mocks of a configuration of which the `locals` keep only a part, such as its `inputs`, or a block's `outputs` or a single one.
- Mocks in a changed copy: a block or configuration that lost or renamed keys, for example those that are null, or that is kept as
  text, for example with `jsonencode`.
- A configuration whose mocks depend on `get_terraform_command()`, because that is `render` during the check.
- What a hook applies by itself, or a made-up value that isn't in `mock_outputs`, such as the default of `try`.

For parts and changed copies, a list in `mock_outputs_allowed_terraform_commands` that isn't empty and lacks `apply` still helps,
because Terragrunt itself then fills in no mocks during an apply. The exception is again a block with `enabled = false`.

Plans don't lock, so they can't leave a stale lock behind. After an apply changes `main`, open PRs are planned again.

### Apply

1. Write `run.json` with status `running` and flush it to disk.
2. Stop with the status `blocked` if there is a block or one can't be read, or if there is any `errored.tfstate` in the working
   directory. In the second case, add a block first. If the search fails, the run fails.
3. Plan all units first, for the counts and a private record.
4. Delete the saved plans and plan JSON, and run the command below, even if some units couldn't be planned: a unit without mock
   outputs can't be before its dependency is applied. Saved plans are **not** used, because a dependent unit may have been
   planned with a mock value. `--out-dir` is an empty directory. It only makes Terragrunt add the unit's path to the arguments,
   and the stand-in for OpenTofu removes it again.

   ```
   terragrunt run --all --non-interactive --no-filters-file --tf-path /scratch/<id>/apply/bin/tofu \
     --download-dir <working directory>/.terragrunt-cache/gruntled-apply-<random> \
     --out-dir /scratch/<id>/apply/applies \
     --report-file /scratch/<id>/apply/report.json --report-format json \
     -- apply -auto-approve -lock-timeout=5m
   ```

   The stand-in overrides `-auto-approve`, and answers OpenTofu's question itself after the last checks. See section 9.

5. Read the report. A unit is `applied` only if the report says `succeeded` and the stand-in saw OpenTofu's last apply of that
   unit succeed. Whatever the result, search the working directory for `errored.tfstate`, because a hook's own apply can leave one
   too. If there is one, its unit has failed, and the private error text and log say where it is. If it belongs to no unit, the
   run has failed. The downloads of earlier runs are searched too.
   If a state wasn't saved, or isn't known to be, the stand-in's block stays. If there is none, add one. See section 9.
6. On full success, update `last-applied.json`. Otherwise follow section 9.

On the server, this comes before it:

1. Each poll asks for the newest commit of `main`, if applying or checking for drift is turned on. If that fails, for example because the branch was
   renamed, the PRs are planned all the same, but the poll doesn't count as successful, see section 11. Otherwise nobody would notice that nothing is applied.
2. The server cleans up, reads the secrets and checks itself, as for a plan.
3. It writes the attempt to `last-applied.json`, fetches `main` and compares it with the last successful apply. If no infrastructure
   file differs, nothing is applied and no check is posted, unless a schedule asked for the apply.
4. It looks for blocks and unsaved states. If there are any, it records a run that is `blocked`, and doesn't touch the checkout of the last
   apply. This comes after the comparison, because nothing would ever replace the failed check of a commit that needs no apply.
5. It deletes the checkout of the last apply and makes a new one in `/data/work/apply`. That is a repo of its own, without a link to
   the server's clone, because the clone can be deleted while someone recovers a state in the checkout.
6. If less than 256 MiB are left for the checkout, the state directory or scratch, it deletes the clone, because many units are applied at
   once and 9 MiB are reserved for each. If less than 16 MiB are left even then, or 25 MiB in the state directory, where that is reserved,
   no unit could be applied. So nothing starts, the attempt doesn't count, and the log says so. It checks this again after the plan. If there
   isn't enough for all units at once, `--parallelism` limits them, so that they don't take the space from each other. If something else
   takes it during the apply, and units fail only because they were refused for that, the attempt doesn't count either. An apply that fills a volume gives back what it had reserved, so afterwards the volume may no longer
   count as full, although it is too full for the next apply.

The checkout is deleted before the next plan, drift check or apply, unless there is a block, an apply is still running or there is an
`errored.tfstate` in it. If there is such a file without a block, the server adds one.

An attempt that fails in these steps doesn't count, because GitHub or the server is to blame. It is repeated after a wait that
starts at the poll interval and doubles, up to 15 minutes. A restart and a scheduled time end that wait, because the reason may be gone.
While `last-applied.json` can't be saved, no attempt starts. Each poll tries to save it, and the attempt starts with the first one that can. A commit that can't be checked out for a reason of its own, such as an
`errored.tfstate` in it, fails at once and isn't tried again. Every attempt from the plan on counts. Until an attempt gets to that,
the commit has no check, and only the server's log says what is wrong, such as a missing secret.

`last-applied.json` has the commit and the run of the last successful apply, whether and since when an apply has started without success after that, the
attempts for the newest commit, whether a commit was given up since, what a schedule has asked for, the drift check that is due, the
result of the last one, and the locks that killed applies have left. If it can't be read or written, nothing is applied, because a later server
could otherwise skip a commit. If it is damaged, it is renamed to `last-applied.json.damaged`, and the server continues as at a first
start.

| What happens | `attempts` in `last-applied.json` | What the server does next |
|---|---|---|
| `main` has another commit | Those of the commit before are forgotten. If an attempt for that is running, it becomes `outdated`, and they are forgotten when it ends | Starts an attempt if something has to be applied |
| An attempt starts | `count` is one higher, `running` | Fetches and compares |
| No infrastructure file differs | Empty. `unchanged` names the commit | Nothing |
| Applies are blocked | `count` is one lower, `blocked` | Waits for `gruntled unblock`, then starts an attempt |
| GitHub or the server is to blame, before the plan | `count` is one lower, `wait` | Starts an attempt after the wait |
| The plan before the apply starts | `run` names the run, because a hook can apply something from now on | Plans. If this can't be saved, it doesn't |
| The plan is done and the apply starts | `applying`. `partial` is set too, until an apply succeeds | Applies. If this can't be saved, it doesn't |
| Every unit was applied | Empty. `commit` and `run` are the new ones | Nothing |
| The attempt failed | Not `running`. `wait`, or `gave_up` after the last attempt | Starts an attempt after the wait, or nothing until the next push or schedule |
| It took too long, or a state may be lost | `gave_up`. `gave_up_for` says why | Nothing until the next push |
| A schedule asks for an apply | `apply_due` is set next to `attempts`. The attempt that starts turns it into its own `scheduled` | Starts an attempt, even if nothing has changed. If it fails, `apply_due` is set again, but not after the last attempt |
| A schedule asks for one while an attempt is running | `apply_due` | Starts another attempt afterwards, if section 9 allows it |
| The server is stopped normally | `count` is one lower, not `running`, and `apply_due` is set again if it was `scheduled`. If the journal says `hidden`, `gave_up`, and `lost_state` names the commit | The next server starts an attempt, or nothing until the next push |
| The server is killed while `running`, and certainly no state is lost, see "Crash recovery" | As in the row above, with `wait`, and `crashes` is one higher. `left_locks` has the locks that it held, until an apply succeeds | The next server starts an attempt after the wait. After 5 crashes the commit gets `gave_up`, and nothing starts until the next push or schedule |
| The server is killed while `running`, and anything is unclear | `gave_up`, and `lost_state` names the commit | Nothing until the next push |

A killed server doesn't use up an attempt, because the commit usually isn't to blame. But if the apply itself is what kills it, for example for
its memory, that would go on without end, and nothing would say so. So after 5 crashes the commit is given up like after its last attempt.

Going back to an earlier commit counts as a new push. So a commit that was given up is applied if it comes again, whatever `main` had in between and
even if nothing was done about that. The exception is a commit that may have lost a state. `lost_state` names each of these until another commit was
applied successfully, and the next commit is applied even if it changes no infrastructure files or is what was applied last.

GitHub's API can answer with an older commit for a while. A single answer like that must not make the server forget attempts or a scheduled apply. So
before it forgets anything, it asks the git remote for the newest commit as well, and takes that. If it can't, the poll counts as one that couldn't ask for `main`.
It does the same before a first start, so an outdated answer can't become the starting point. If git hangs, it is stopped after 30 seconds. New
commits of PRs are noticed that much later then, with each such poll.

If `GRUNTLED_BRANCH` is changed, the newest commit of the new branch is compared with the last
successful apply like any other, so it is applied at once if infrastructure files differ.

**If something can't be saved** at the end of an apply, for example because a volume is full, the server first makes space: it deletes the
clone and what plans have left, but nothing of the apply. It keeps in memory what still can't be saved, and tries again with every poll, also
without GitHub. The log says so once. The apply still counts as successful if every unit was applied, so the open PRs are planned again at once. The check is
posted once the run could be saved. If the server is restarted before that, the next one gives the run an end, see "Crash recovery" in
section 9.

Checks are posted for the newest 20 applies only, because reading all of them with each poll would take too long. So after an outage with
more applies than that, some commits have no check.

An apply needs current sources too, but its download directory must stay until the run is resolved, because `errored.tfstate` is
written there. `gruntled apply` deletes it only when every unit was applied and the search found nothing. Don't use `--source-update`.
A plan searches its downloads as well before it deletes them, because a hook can apply something. If it finds a state, the run
fails and the downloads stay.

If another apply holds the lock of a unit's state for longer than 5 minutes, the unit has failed. Its private error text names
the holder, as `user@host`. Public output only says that a state is locked and which run has the details.
If the state can't be locked for another reason, such as denied access, the unit has failed too, but nothing says that it is
locked.

Counts on an apply are labelled "planned", since they come from step 3. A unit that couldn't be planned has none.
This adds one plan to each apply.

### Drift

1. Check out the commit in `last-applied.json`, so unapplied changes aren't reported as drift.
2. If an apply has started since that one and didn't succeed, report "not converged" instead of checking for drift. What is missing of that
   apply would look like drift. This also applies if only some units failed.
3. Plan all units as above.

Steps 1 and 2 belong to the server. `gruntled drift` has no `last-applied.json`, so it checks the checkout it runs in, and
changes there that aren't applied yet count as drift.

A server that applies nothing can't know what somebody else has applied. With only a drift schedule, it compares with the newest `main`, even
if there is a `last-applied.json` from a time when it applied. So what is merged but not applied yet counts as drift there too. If the last apply of that time didn't succeed, the
result stays "not converged" until applying is turned on again and an apply succeeds.

| Result | Meaning |
|---|---|
| `clean` | Every unit succeeded with no changes |
| `drifted` | Every unit succeeded and at least one has changes |
| `incomplete` | Any unit failed, was blocked or is unknown, even if others show drift |
| `not_converged` | The last apply didn't succeed, so nothing was checked |

Only `clean` can close the drift issue.

`not_converged` has no run. It begins as soon as an apply ends without success, not only with the next check. Its time is when the first apply started that didn't succeed since the last
one that did. If the server was killed, that is when the attempt began. `last-applied.json` has it as `partial_since`, and `status.json` as `not_converged_since`. An apply that starts
also forgets the result of the last check, because that was about something else. So neither the UI nor the metrics show an
old `clean` as the current state.

If the server is to blame because a check couldn't start, the check is repeated after a wait, like an apply. A check that crashes the server 5 times
is `incomplete`. None of its runs has an end, so `status.json` says when it was given up, as `drift_check_crashed_at`. A drift check has the lowest priority, but once it runs only a stop of the server interrupts it, so a PR can wait for up to `RUN_TIMEOUT`.
A check that can't be recorded in `last-applied.json` doesn't start. The poll that can save it again queues it.

| What happens | `drift_check` in `last-applied.json` | What the server does next |
|---|---|---|
| A first start | `pending`, `first` | Checks |
| A time of the schedule comes | `pending`, `due_since` | Checks, after applies and plans |
| Another one comes while the check waits | The same | One check for both |
| A check starts | `running`. `commit` is what it checks | Checks |
| A time comes while it is running | `again_since` | Another check afterwards |
| The check has a result | Empty, or `pending` for `again_since`. The result is in `last_drift_check` | Posts the result if `DRIFT_ISSUE` is on |
| The server is to blame, or is stopped | `pending`, not `running`. `wait` if it is to blame | Checks again |
| The server is killed | `crashes` is one higher, and `wait` | Checks again, or after 5 times the result is `incomplete` |
| An apply starts | Only what the schedule asked for stays. `last_drift_check` is empty | Checks after the apply |

### First start

With no `last-applied.json`, the runner records current `main` as the starting point, applies nothing and runs a drift check. The same happens if the volume is lost.
This is only done if applying is turned on. The drift check is dropped once an apply starts, because its result would say nothing then. One that
a schedule asked for is done after the apply.

## 6. Data formats

### Unit status

| Status | Condition |
|---|---|
| `no_changes` | Report says `succeeded`, plan JSON exists, all counts are zero |
| `changes` | Report says `succeeded`, plan JSON exists, at least one count is above zero |
| `failed` | Report says `failed` |
| `blocked` | Report says `early exit` |
| `applied` | Applies only: the report says `succeeded`, and so did OpenTofu |
| `unknown` | Not in the report exactly once, missing or invalid plan JSON (including `errored: true`), a plan that can't be shown or isn't known to be full, or an unrecognised value |

For an apply, `applied` replaces the first two, and the plan before it has no influence on the status. The expected unit list
comes from `terragrunt find`, plus the `terragrunt.hcl` files on disk, so a unit missing from the report is noticed. Stacks in
that list are skipped, because only the units they generate are planned.

### Counting

| Plan JSON | Counted as |
|---|---|
| `["create"]` | create |
| `["update"]` | update |
| `["delete"]` | destroy |
| `["delete","create"]` or `["create","delete"]` | replace |
| `["forget"]` | forget |
| `["forget","create"]` | one forget and one create |
| `importing` is set | import, in addition to any action |
| `previous_address` is set | move, in addition to any action |
| `output_changes` other than `no-op` | output change |
| `["read"]`, or `["no-op"]` with none of the above | not counted |
| Anything else | unit becomes `unknown` |

### Risk level

| Level | Rule |
|---|---|
| High | Any destroy, replace or forget, or any unit failed, blocked or unknown |
| Medium | Any update, import or move |
| Low | Only creates or output changes |
| None | No changes |

An apply's level comes from its planned counts. It is high if a unit wasn't applied or couldn't be planned.

A resource that is forgotten and then created again is high risk because of the forget.

### `summary.json` (safe to publish)

```json
{
  "schema": 1,
  "run_id": "20261226T140312Z-plan-pr189",
  "kind": "plan",
  "pr": 189,
  "commit": "c15c54e",
  "result": "complete",
  "risk": "high",
  "tools": { "terragrunt": "1.2.4", "opentofu": "1.13.14" },
  "units": [
    {
      "name": "infrastructure/mikrotik/router-rb5009/services/firewall",
      "status": "changes",
      "provisional": false,
      "counts": {
        "create": 1, "update": 2, "replace": 0, "destroy": 1,
        "import": 0, "forget": 0, "move": 0, "output": 0
      }
    }
  ]
}
```

`provisional` is true when a unit this one depends on, directly or through other units, also has changes in the same plan. Its real changes may differ after the dependency is applied, so a unit with no changes can be provisional too.

- `result` is `complete` when every unit was planned, or applied in an apply, otherwise `incomplete`. A drift check says
  `clean` or `drifted` instead of `complete`, see section 5.
- `counts` is left out for a unit that wasn't planned, because zeros would look like no changes.
- An apply has `planned_counts` instead of `counts`.
- The run ID is the UTC start time and the kind, plus the PR if there is one. If it is taken, it gets a suffix: `-2`, `-3`.
- `removed_units` names the units and stacks that a PR deletes, see section 11. It is left out if there are none, and only the
  plan of a PR can have it.
- For a PR, `commit` is the PR's newest commit, not the merge that was planned.
- A CLI run has no `pr`. Its `commit` is the short `HEAD`, read before Terragrunt creates files. It is left out when there
  is no git repo or there are uncommitted changes, including untracked files.
- An apply that was blocked has no `summary.json` either, only a `run.json` with status `blocked` and the private log, which
  names the files.
- An interrupted run has no `summary.json`, only a `run.json` with status `interrupted` and the private log. The same goes
  for a run that couldn't list its units, with status `failed`.
- An apply that is interrupted after its plan does have a `summary.json`, because some units may have been applied. Its status is
  `interrupted`, unless every unit was applied anyway. The same goes for one that couldn't list its units afterwards.
- If every unit was applied but the scratch files or downloads can't be deleted, the status is `failed` and `result` is still
  `complete`.
- A signal that arrives while the results are being saved is ignored. Every unit is planned and the scratch files are gone
  by then, so the run finishes normally.

### Private bundle

```
private/plans/<unit>.txt     tofu show output
private/errors/<unit>.txt    error text from the report
private/log.txt              Terragrunt log
```

A PR can make all of these huge, and they stay for as long as the run. So a plan or drift check saves at most:

| What | Limit | What happens to the rest |
|---|---|---|
| Log | 16 MiB | The first and the last 8 MiB stay. A line between them says how much was cut, and so does `log_cut` in `run.json` |
| Readable plans of all units | 32 MiB | A unit whose plan doesn't fit is `unknown`, so the plan isn't complete. Its error text says why |
| Error texts | 1 MiB for a unit, 8 MiB for all | The beginning and the end stay, with a line between them |

The limits are far above what a normal plan needs. The log takes no space in scratch: `gruntled` reads
everything that Terragrunt prints and keeps only the beginning and the end, in memory. So Terragrunt never fails because of
the limit. The log of an apply is never cut and goes through a file in scratch, because it can contain a printed state. An apply's plans
and errors aren't cut either. Names and the number of units have no limit. A `summary.json` above 16 MiB is saved
but not read, so what happened in that run is shown as unknown and never counts as complete.

`tofu show` hides only values marked sensitive. Anything a provider or module failed to mark is visible in the private UI.

### `run.json`

Holds the run's kind, commit, attempt number, start and end times, status and the lock identity used. The server's runs also have
`head` with the full hash of the commit, `posted_at` once GitHub has the check, and `applied_run` with the ID of the last successful
apply before a plan. A PR run also has `pr` and the PR's `title`. It also has `removed_units`
like `summary.json`, and `not_planned` with the value `merge_conflict` after one, because a run that fails early has no
`summary.json`. The other values are `gave_up` and `unsaved_state`, see "Attempts" in section 5, and `committed_state`, see section 9. No other kind of run has
`pr` or one of these values. An interrupted apply of the server that never said how it ended has one of five others, see "Crash recovery" in section 9.

Plans take no lock, so theirs has no lock identity. An apply's is the `user@host` that OpenTofu writes into its locks. Status is `running`, `succeeded`, `failed`, `interrupted` or `blocked`. A drift check that finds drift has `succeeded`. Files are written to a temporary name and then renamed, so the UI never reads half a file.

A run's directory is created and deleted under a name that starts with `.tmp-` and renamed, so readers find a run with its
`run.json` or not at all. If gruntled is killed in between, readers ignore what is left, and a later run deletes it once it is an hour old.

### `status.json`

The UI container can't reach GitHub, so the server saves what it learns there after every successful poll, but not
when it lists the PRs again before a post. After a poll that couldn't list them, it only updates `blocked`. After one that listed them but
couldn't ask for a `main` that the server needs, it updates everything but `polled_at`. If there never was a successful poll, it saves nothing then:

```json
{
  "schema": 1,
  "repo": "owner/name",
  "branch": "main",
  "polled_at": "2026-12-26T14:06:00Z",
  "poll_interval": 60,
  "retain_applies": 7776000,
  "retain_runs": 2592000,
  "pull_requests": [
    { "number": 189, "title": "Add a rule", "head": "c15c54e..." },
    { "number": 190, "title": "From a fork", "head": "7be10d2...", "skipped": "fork" }
  ],
  "blocked": { "since": "2026-12-25T20:52:00Z", "units": ["infrastructure/dns"] },
  "not_converged_since": "2026-12-25T20:49:00Z",
  "next_drift_check": "2026-12-26T22:24:00Z"
}
```

- `pull_requests` is there even if it is empty, because readers must be able to tell none from unknown.
- `poll_interval` is `GRUNTLED_POLL_INTERVAL` in seconds, rounded up. The UI needs it to tell a slow server from a silent one.
- `retain_applies` and `retain_runs` are the periods from section 10 in seconds. The UI says how long runs are kept only if it knows both.
- `retried` is in a PR if somebody asked for another plan. It is the ID of the run that doesn't count any more, and means nothing once there is a newer one.
- `skipped` says why a PR isn't planned: `fork`, `other_branch` or `no_infrastructure_changes`. The last one is only about `head`.
  A merge conflict isn't one of them, because it has a run.
- `blocked` is there only while applies are blocked, also if applying is turned off. `units` is `null` if nobody knows the unit, for
  example because a hook of a plan left the state. `since` is `0001-01-01T00:00:00Z` if nobody knows that either.
- `not_converged_since` is there only if the last apply didn't succeed, see "Drift" in section 5. It is missing while an apply is running. The runs don't always
  say this: a server that was killed leaves an apply that never ended.
- `drift_check_crashed_at` is there only if the last drift check was given up after 5 crashes. The UI then shows that instead of an older check.
- `next_drift_check` is there only with a drift schedule. If a check is due but hasn't ended yet, this is the time in the past when it should have
  started, and the UI says that it is late.
- The last apply and the last drift check aren't in it, because the runs themselves say more.

### Reading results

Runs are read while they are written and deleted, and by versions that didn't write them. So a run is shown as planned, applied,
clean or drifted only if all of this is true:

- `run.json` names this run, with the kind and PR that are in its ID, says `succeeded` and has an end. For a PR, it names the
  commit, and `head` starts with it.
- It started when its ID says, didn't end before that, and neither time is in the future. Clocks may differ by 5 minutes.
- `summary.json` names the same run, kind, PR and commit and has a known schema.
- Every unit is listed once, says whether it is provisional and has a known status that means success, with counts that fit it.
- `run.json` and `summary.json` name the same `removed_units`, and neither has a `not_planned`. Only a failed plan of a PR can have one.
- Counts have every kind of change and no unknown one. A missing number is never zero, and one above
  1,000,000,000 is wrong. A new kind therefore needs a new schema.
- The result and the risk are the ones that these units lead to. The risk of an apply only has to be a known one.

Otherwise the run is failed, interrupted, blocked or running if `run.json` says so, and unknown if not. The page says what is wrong
with an unknown run. An apply whose status is `failed` although its `result` is `complete` is shown as failed, but the page says
that every unit was applied, if the units say so too. A run that says `running` although a newer one has started is "Not finished", which is a result of its own in
lists and filters.

A plan is compared with the newest commit of its PR, so the plan of an older commit never stands for the PR. If a newer plan is so
damaged that it doesn't name its commit, it hides the older ones, because it could be for the same commit. The ID still says which
PR it was for.

A `status.json` that can't be read, or lacks `polled_at`, `pull_requests` or a PR's number or commit, or was polled in the future, could have said that applies are blocked. The overview
then says that nobody knows, whatever the last drift check found. Without the file there is no server, so nothing is missing.

## 7. GitHub output

| Situation | Check conclusion |
|---|---|
| All units planned, no destroys, replaces or forgets | `success` |
| All units planned, some destroys, replaces or forgets | `neutral` |
| Any unit failed, blocked or unknown, a merge conflict, an `errored.tfstate` in the commit, a state that a hook may not have saved, or gruntled gave up | `failure` |
| No infrastructure changes | `success` |
| The PR comes from a fork | `neutral` |

`neutral` marks the risk without blocking the merge.

The check is called `gruntled plan`. Its `external_id` is the run ID, or names the PR and the reason if there is no run. So
posting a result again updates the check instead of adding another. It shows the same table as the comment and links to the
run. A run that failed before its units were known has no `summary.json`. Its check fails without a table, and only the
private log says why. After a merge conflict or if the commit contains an `errored.tfstate`, the check says so, but only the private log names the files.

Each PR has one comment, which shows the result for the commit that it names and is updated in place. It starts with an
invisible marker, and only a comment that the App itself posted is updated. PRs that aren't planned get no comment, but one
that already exists is updated, so that it doesn't go on showing a plan that no longer counts. That includes PRs that now
target another branch, which get no check. If GitHub's answer to an update is lost, the comment counts as unknown and is
updated again.

Unit names come from directories in the PR, so they are untrusted. They are shown as code, and backticks, pipes and
characters that can't be printed are replaced by `?`. So a name can't add links, mention anyone or break the table.

Example comment:

```
gruntled plan: HIGH risk, not every unit was planned (commit c15c54e)

| Unit                      | Status  | Create | Update | Replace | Destroy | Other |
|---------------------------|---------|-------:|-------:|--------:|--------:|-------|
| router-rb5009/firewall    | changes |      1 |      2 |       0 |       1 |       |
| router-rb5009/dns-server  | failed  |      - |      - |       - |       - |       |

1 unit removed, resources not destroyed: router-rb5009/old-vlan

25 units have no changes.

Full plan: https://gruntled-mikrotik.example/runs/...
```

Applies post a check on the `main` commit, called `gruntled apply`. Failed units never include the error text.

| Situation | Title | Check conclusion |
|---|---|---|
| Every unit applied | Applied to N units | `success` |
| Some units failed, were blocked or are unknown | Not every unit was applied | `failure` |
| Failed before its units were known | The apply failed | `failure` |
| Not started because of a block | Applies are blocked | `failure` |

The table has the planned counts, and lists only units with changes and those that weren't applied. A commit has one such check, which
every attempt updates. So once an attempt succeeds, the commit no longer shows a failure. Only the newest attempt of a commit is
posted. It is posted even if `main` has moved since, because it says what happened to the infrastructure. A commit that changes no
infrastructure files gets no check. If every unit was applied and only the cleanup failed, the check passes, although the run failed.

With `DRIFT_ISSUE`, one issue shows the last drift check. It has the same table as a comment and links to the run.

| Result | Issue |
|---|---|
| `clean` | Closed. If there is none, none is created |
| `drifted` | Open, "Drift in N units" |
| `incomplete` | Open, "Not every unit could be checked for drift", or "The drift check failed" if its units aren't known or its run can't be read any more. Without a run, there is no link |
| `not_converged` | Open, and says that the last apply didn't succeed. It has no table and no link |

**Limit:** two servers with the same App for the same repo, for example for two working directories, share this issue and overwrite each other's result. Turn it on for one of them only.

The same issue is updated and reopened each time. It is found by an invisible marker, and only an issue that the App itself created counts, so
nobody else's is changed. If somebody closes it, the next check that isn't clean opens it again. A new result replaces one that couldn't be
posted, and posting is tried again like that of a check. If an apply has started since, the result isn't posted any more, and the issue stays as it is until the next check.

[deployment.md](deployment.md#before-you-start) lists the permissions that the GitHub App needs.

## 8. Security model

| Threat | Protection | Remaining risk |
|---|---|---|
| Plan contents reach public GitHub | `PublicSummary` type; the CLI prints only the summary unless it writes to a terminal or full output is requested | Unit names and counts are public |
| Private data reaches the server's own log | For an error, it says only a fixed reason. The details, which can include file names, URLs and what git or GitHub said, go to `last-problem.txt` | None known |
| A fork PR runs code with credentials | Forks are never checked out or planned | None from this path |
| A same-repo PR runs malicious code | Only collaborators and bots can push branches; Renovate's 3-day release age | A bad provider version runs with real credentials during a plan |
| Terragrunt reads the GitHub App key | The child process gets only the Terragrunt secrets | Same user and container, so malicious code could still read the file |
| UI is compromised | No credentials, read-only results, and only the directory for requests can be written to. The server looks only at the names in it, and checks each against the open PRs | Stored plans can be read, open PRs can be planned again, and the volume can be filled |
| A website makes the reader's browser ask for a retry | The UI refuses a POST that a browser sends for another site | None known |
| Somebody without access to the repo comments `/gruntled-retry` | GitHub is asked whether the author can push | One request to GitHub for each author and poll |
| Private data reaches the UI's log | It logs only its address and fixed texts about its configuration and the results directory. Never requests, run IDs, unit names, plans or error texts | Names of environment variables that look like credentials |
| A website points its own name at a UI on localhost, and reads it through the reader's browser | The UI answers only to `localhost`, IP addresses and the host in `GRUNTLED_PUBLIC_URL` | None known |
| Someone reaches the UI directly | Published only on localhost, or restricted to the proxy by a NetworkPolicy | The UI has no login of its own, so exposing its port exposes every plan, and lets anyone retry them |
| Plan text contains HTML | All output is escaped and a strict content security policy is set | None known |
| Plan text hides or reorders something with invisible or right-to-left characters, or with terminal codes | They are shown as codes, such as `<U+202E>`. Only complete colour codes are left out, and never any text | Letters that look alike, and the two variation selectors that follow emoji |
| A URL or a unit name leads to another file | Run IDs must match a strict pattern, and files are opened only inside the run's own directory | None known |
| Someone reaches the server's port | It serves only `/metrics` and `/healthz`. The metrics are numbers with labels from a fixed list, without any names, titles or texts | It has no login, so whoever reaches it learns how many units, failures and queued runs there are |
| State bucket is exposed | OpenTofu state encryption | Anyone with the passphrase can read the state |
| The volume is read | Saved plans and plan JSON stay in memory-backed storage | Readable plans are on the volume. So is any `errored.tfstate`, in plain text until phase 3 turns encryption on |

### Access the UI doesn't need

`gruntled ui` writes nothing but requests for retries, starts no other program and connects to nothing. It still checks what it was given when it starts:

| It finds | Response |
|---|---|
| Anything in `GRUNTLED_SECRETS_DIR` | It refuses to start and says why, because only a wrong mount can cause this |
| Environment variables that look like credentials | A warning in the log with their names. On a laptop this is normal |
| A results directory that it could write to | A warning in the log. On a laptop, the reader usually owns the directory |

### Secrets

- `/secrets/terragrunt/`: one file per environment variable. Only these are passed to Terragrunt, along with `HOME`, `PATH` and fixed `TG_*` settings, which a secret can't replace. When the stand-in applies a unit, it adds `TF_INPUT=0`, which nothing can replace either, see section 9. Settings that section 5 removes are removed here too. OpenTofu gets the same, plus the marker `GRUNTLED_STAND_IN` when Terragrunt starts it. During the server's applies, the stand-in's directory is first in the `PATH`, and `GRUNTLED_STAND_IN_DIR` names it. During an apply, Terragrunt gets a second copy of each, see section 5. One line end at the end of a file is ignored, and so are hidden files.
- `/secrets/app/private-key.pem`: the GitHub App key. It is never placed in a child environment.
- Files are re-read before every run. `cloud-terraform` replaces the TrueNAS and MikroTik state keys every 7 days, so a value read once at startup would stop working.
- Mount the whole directory, not single files. Kubernetes `subPath` mounts and Docker single-file mounts can keep showing the old file after a secret is replaced.
- `HEARTBEAT_URL` can contain a token, but it is a variable, because it gives access to nothing else. No log, metric, page or error repeats it, and a redirect isn't followed.
- `TF_ENCRYPTION` is delivered the same way. Keep the passphrase in 1Password with an offline copy: **losing it means losing the state**.

## 9. Failure handling

| Failure | Response |
|---|---|
| Plan fails or takes too long | Check fails. No automatic retry; a new commit or a [retry](#triggers) starts another plan |
| Apply fails | Retry with backoff. The server re-reads the secrets and uses the newest `main`. The CLI uses its own environment and checkout again |
| All apply attempts fail | Alert once. The next push or schedule tries again |
| State can't be saved, or may not have been | No retry. Keep the block and the checkout, alert |
| Lock held by someone else | Counts as a failed attempt, so it retries |
| GitHub unavailable | Keep the result on disk and post it later, unless the PR has been closed or has a new commit. If PRs can't be listed, polling backs off, up to 15 minutes, until a list works again. A download or post that fails is tried again with growing waits of its own, see section 5, and slows down neither polling nor other PRs. If a commit can't be downloaded, `main` is tried alone, and the PR is only blamed if that works, see section 5 |
| Volume full | Start no new runs, and alert through `gruntled_volume_full`. Expired runs are still deleted. The next poll that finds enough space starts runs again. Section 5 says what happens to a plan that was running |

Default retries are 3 attempts, waiting 1 minute and then 2, doubling up to 15 minutes. A newer push replaces a waiting retry.

Each attempt is a run of its own, with its number in `run.json`. Any failed attempt is retried, also one that failed before
anything was applied, except in these cases:

- A state wasn't saved, or may not have been.
- Applies are blocked.
- `gruntled` got a signal, during the attempt or the wait. During a wait it ends right away.
- It reached `RUN_TIMEOUT`, which only the server has.
- Every unit was applied, and only the cleanup failed. On the server, this doesn't count as a successful apply, so the next commit is
  applied whatever it changes.

On the server, a commit whose attempts have all failed isn't applied again until the next push or the next time of `APPLY_SCHEDULE`, which starts
with the first attempt again. That also survives a restart. A schedule also applies a commit again if every unit was applied and only the
cleanup failed, or if it couldn't be checked out. It never does after `RUN_TIMEOUT`, because the next attempt would take as long and create
again whatever the last one was stopped at. It also never does if a state may be lost, or if `last-applied.json` is from an older version
and doesn't say why the commit was given up. The log says when a scheduled apply is skipped. A commit whose apply may have lost a state is never applied again, not even after `gruntled unblock`, because the
operator has to look at the result first. A commit that only came while applies were blocked is applied after `gruntled unblock`.

After a restart, an attempt that never ended is repeated only if it is certain that no state was lost, see "Crash recovery". It doesn't count then,
but a commit is given up after 5 crashes. A missing block doesn't prove that nothing was lost, because the operator can have run `gruntled unblock` before the server started again. So
`last-applied.json` names the run before that can change anything, `gruntled unblock` changes neither that nor the journal, and the server reads
both before it asks GitHub for anything. If the server is stopped normally and has to interrupt an apply, as described in "Shutdown", the
attempt doesn't count. One that had failed or reached `RUN_TIMEOUT` before the interrupt does.

### Blocked applies

An apply blocks later ones if any of this is true:

| Sign | Why |
|---|---|
| There is an `errored.tfstate` anywhere in the working directory, whichever run left it | OpenTofu couldn't save this state |
| OpenTofu failed and printed that it couldn't save its state, or that it was interrupted twice | It may have been unable to write the file too, and then prints the state. The text is only used to be more careful |
| OpenTofu, its stand-in, `gruntled` or the container was killed between the stand-in's approval and the end of the apply | Nobody knows what OpenTofu saved |
| OpenTofu failed while less than 1 MiB was free in the state directory | What it printed may be missing |
| The search for `errored.tfstate` failed | There may be one |

**Records.** Each apply of a unit has its own files in `blocked/` of the state directory. A `.json` record holds the time, the run,
the unit and the working directory. Next to it, `.stdout` and `.stderr` hold what OpenTofu prints. They can contain a state, so all of it
is private. The stand-in flushes the record to disk before OpenTofu may change anything, and deletes it only once the state is known
to be saved. So nothing has to be written after a failure, and a crash at any point in between blocks. Once OpenTofu may have changed
something, nothing distinguishes a crash that lost the state from one that didn't, so both need `gruntled unblock`.

OpenTofu inherits a lock on `.stdout`. As long as it holds that, the record means that an apply is running, and doesn't block a run
from starting. If OpenTofu fails before its question, nothing has changed. Then there is no record, unless it says that it couldn't
save its state. Outputs without a record hold a readable plan. An apply deletes them once they are a day old, like records that
were never finished. That is long, because on Docker Desktop the host can't see that an apply in a container still needs them.

**The last checks.** Apply B can wait for a lock while apply A holds it, fails to save its state and releases it. So the checks at the
start of B, or before it waits, are too early. The stand-in starts OpenTofu without automatic approval. OpenTofu then locks the state,
plans, prints its question and waits. At this point, the stand-in checks for blocks and for any `errored.tfstate` once more, writes
its record and answers. If another run's apply of the same unit is just ending, it waits until that has saved its state or not. If a
check fails, or if it can't read what OpenTofu prints, it closes the input. The very last check is whether `gruntled` is stopping the applies,
because the others take time. So nothing is approved after an interrupt or the time limit. OpenTofu then gives up without a change and releases the
lock, and that leaves no block. OpenTofu doesn't ask if there is nothing to change, and then
nothing can be created twice. It never asks for anything else, because `TF_INPUT=0` is set.

**Backends without a lock.** All of this relies on OpenTofu holding the lock when it asks, because only then is its plan up to date. S3
without `use_lockfile` has none. So before the stand-in starts OpenTofu, it locks a file for the unit in `blocked/`, and OpenTofu
shares that lock until it ends. The lock is shared if the backend is known to lock the state: `s3` with `use_lockfile` or
`dynamodb_table`, `local`, `azurerm`, `gcs`, `kubernetes` and `pg`. Those applies wait for each other as before. For any other backend it
is exclusive, and nothing waits: if two runs apply the same unit at once, the later one is refused, and the normal retry makes a new plan.

This leaves some gaps:

- `use_lockfile` relies on the storage to refuse a second write with `If-None-Match`. S3-compatible storage that ignores that gives the
  lock to everyone, so overlapping applies aren't safe there, and nothing notices it. [cli.md](cli.md#where-blocks-are-kept) has a check for it.
- A copy of a checkout has the same `checkout-<random>` file, also one in an image. It can't be told from a checkout that was moved, so
  `gruntled unblock` in a copy can clear the block of the original.
- A process that a killed apply leaves behind can keep the lock on the unit's file. Applies on backends without a lock are refused until
  it ends, and the error says so. After an apply that ends normally, the stand-in unlocks the file for all of them.
- Applies only see each other's blocks and locked files if they share the state directory or the checkout. OpenTofu's lock says nothing about how the
  last apply ended. So a laptop and the server don't stop each other after a failure that still released the lock.
- An apply that a hook runs may have a saved plan or its own arguments, so it is checked and recorded before it starts, not after it
  has the lock. One that a hook runs during a plan, or without the stand-in, has no record. Only its `errored.tfstate` blocks, and on the
  server the journal, see "Crash recovery".

**Space.** OpenTofu may fail to write `errored.tfstate` for the same reason as the state. So 8 MiB are reserved for `.stderr`, where it prints the state, before
it starts, and 1 MiB for `.stdout`, where the file system can do that, and the record already exists. No apply starts with less than 16 MiB left in the
checkout, the state directory or scratch after that. A state larger than the reservation, or a disk that fails, can still lose the state, but not
the block. The outputs are kept in the state directory because scratch and the results can be gone with a container.

**States that plans leave.** Plans and drift checks aren't blocked, and save no state themselves. But a hook in one can apply something. The
plan left a state if there is an `errored.tfstate` in its downloads, if it can't search them, or if the output contains any of OpenTofu's messages
about a state that it couldn't save, or an interrupt that kept it from trying. A hook that an apply runs outside the stand-in is
covered by the same messages. `gruntled` reads all of the output for that, also what the limits in section 6 leave out of the
log. A plan before an apply and any plan of the server also search the source directories. The CLI's other plans can't tell a file there
from an old one, and the next apply finds it anyway. Such a run fails, isn't tried again, and adds a block at once.

The server's plan checkout doesn't stay, so the server moves each `errored.tfstate` before it deletes the checkout:

- It becomes `/data/work/unsaved-state/<PR>/<hash>/errored.tfstate`, with the original path in an `about.txt` next to it. The PR is
  `unknown` if the volume was too full to remember it. The same content again takes no more space.
- At most 16 MiB of one PR and 64 MiB in total are kept, because a PR can write files with this name as well. Each counts as 16 KiB or
  more. Anything beyond that, or that isn't a file, is deleted. One empty `not-kept/errored.tfstate` for the PR takes its place, and its
  `about.txt` says how many there were and names one of them.
- Any `errored.tfstate` in the work directory blocks applies. The server also makes sure that there is a record about the whole work directory,
  but the check before an apply doesn't rely on that. So nothing is lost if the server is killed during the plan, or between the move and
  the record. The next server moves what is left before it starts a plan.
- Moving is only a rename, and the clone isn't needed. A new directory needs a little space, so on a full volume the clone is deleted first.
  If a file can't be moved all the same, the whole checkout is renamed to `/data/work/.gruntled-unsaved-<PR>`, with `.2`, `.3` and so
  on at the end if there is one already. Applies are blocked, other PRs still get their plans, and each cleanup tries again to move the
  file. Only if that rename fails too does the checkout stay in `plan`. Then no PR is planned until the operator has solved the problem.
- Nothing limits how much space the checkouts that were set aside take. A commit can add only one, because it isn't planned again. If they fill
  the volume, the server plans nothing and says so.

A PR that contains an `errored.tfstate` fails and blocks nothing, because its state isn't lost. The server looks for files and
links of that name in the merged commit before it checks anything out. So whenever it is killed, every such file in the checkout is
from a hook. The public check says why the PR failed, but not where the file is. If `main` has one, each PR fails until one deletes it.

This leaves some limits:

- A hook or a remote module can bring a file with this name that has nothing to do with a state. It blocks applies too. The same goes
  for output that only quotes one of OpenTofu's messages. Only people who can push to the repo can do that, and `gruntled unblock` ends it.
- A state that a hook's OpenTofu printed is only in the log and the error text of the unit. Those of a PR's plan or a drift check
  can be cut, and then the state is lost, but applies are still blocked. The same goes for the whole log if it can't be saved even after the server has
  made space. If the server is killed before such a plan ends, not even the block is certain, and the commit can be planned again.
- A state that a hook leaves outside the checkout isn't found.

`gruntled unblock` deletes the records that it has checked, and no other. It searches the working directory here, the server's work
directory if there is one, because a killed server may not have a record yet, and the directory of each record. It refuses if:

- it finds an `errored.tfstate`, or a `.stdout` or `.stderr` with a printed state. The user deletes those after the recovery. OpenTofu
  prints the state before it says why, so any line in `.stderr` that starts with `{` counts, even if the rest is missing.
  With `TF_LOG=json` that includes the log. [cli.md](cli.md#recovering-a-state) says how to tell them apart.
- it can't search a directory, or can't read a record.
- the checkout of a record isn't there, or is another one at the same path. Each checkout gets a file `checkout-<random>` in `.gruntled/`
  of the working directory, and the record has its name. The checkout can be the one here, because a container sees it under another
  path. If the file couldn't be created, no apply starts. A block that is added for another reason then has to be deleted by hand.
- an apply is still running.

Otherwise it takes the user's word that the states were checked. It says where it looked. Without `GRUNTLED_STATE_DIR`, that includes
`/data/state` if it exists, because the variable is usually not set in the server's container. It prints paths only on a terminal or
with `--output full`. If a record is damaged or its checkout is gone for good, the user has to delete the record by hand.

### Shutdown

1. On SIGTERM, stop polling and taking new work. Cancel a running plan.
2. Let a running apply finish. Terragrunt runs in its own process group so it doesn't receive the container's signal.
3. One minute before `SHUTDOWN_TIMEOUT` ends, stop the apply as described below, so OpenTofu can stop and save state. If the timeout is
   shorter than two minutes, this happens after half of it. The run is `interrupted`, and the next server applies the commit again, unless something in the repo
   can apply things unnoticed, see "Crash recovery".

Meanwhile the server is healthy, so nothing restarts it. The check of the apply is posted by the next server.

`gruntled apply` has no queue, so it skips to step 3 after the first SIGINT, SIGTERM, SIGHUP or SIGQUIT. An apply stops like this:

1. The stand-ins for OpenTofu start no more applies. Each sends its OpenTofu one SIGINT and ignores every other signal, because a
   second one makes OpenTofu stop without saving its state.
2. `gruntled` waits until they are done, without a limit. It tells by a lock on a file that OpenTofu shares with its stand-in, so
   it also waits if something killed only the stand-in. That OpenTofu gets no interrupt and finishes its apply. If `gruntled`
   can't stop the applies or can't check the lock, it keeps trying.
3. Only then does it send SIGINT to Terragrunt, and SIGKILL after 40 seconds. Terragrunt would have killed OpenTofu 30 seconds
   after an interrupt.

If Terragrunt ends by itself while something is still being applied, for example because the system killed it, steps 1 and 2 are
the same. So a stand-in that Terragrunt had just started can't begin an apply after `gruntled` has stopped waiting. The private
log says that this happened, and has what OpenTofu printed.

Two things aren't covered:

- OpenTofu that a hook runs itself during a plan, or without the stand-in. After an interrupt, a commit with such a hook isn't applied again. `gruntled` doesn't wait for it before it stops Terragrunt, and
  it can be killed before it has saved its state. Only the server's applies put the stand-in on the `PATH`, see "Crash recovery".
- Processes that a provisioner leaves in the background. They are killed when OpenTofu ends.

More signals to `gruntled` change nothing. A plan changes nothing, so it is killed 5 seconds after an interrupt.

Set `SHUTDOWN_TIMEOUT` at least a minute above the longest normal apply, starting with 15 minutes, and the container's stop timeout a minute above that. Docker's default is only 10 seconds. A hook that ignores
signals makes a stop take about 30 seconds longer, because Terragrunt waits that long before it kills the hook. That comes out of the minute from step 3, so the
container gets a minute more.

### Crash recovery

On startup, any `run.json` still marked `running` becomes `interrupted`. For an interrupted apply:

1. If there is a block, or the work directory contains `errored.tfstate`, applies are blocked, so alert and stop here. The server
   can't clear a block itself: after a crash during an apply, nobody knows what OpenTofu saved.
2. Otherwise, clear leftover locks before each unit's next apply, but only those that this app's killed run is proven to have held.
3. Leave any other lock. The apply waits for it as usual and then fails, and the log says why.
4. Apply current `main`. The commit whose apply was killed is only applied again if it is certain that no state was lost.

**The journal** gives that certainty. Something that is missing, such as a block, can't: `gruntled unblock`, a manual cleanup and a full volume all
look like that too. So the server's applies write `apply-journal` in the state directory, and nothing starts if that fails:

- The server replaces it by an empty one for the run, and then names the run in `last-applied.json`. Both happen before Terragrunt plans,
  because a hook can apply something during the plan already.
- The stand-in adds three things about an apply: the lock that it is known to hold, that it begins, before the stand-in approves it, and that its
  state is saved, once its record is deleted. Each line is flushed to disk before the next step.
- The next server closes it, after which nothing that outlived the last one can begin an apply. No state was lost only if the journal
  is complete, belongs to the run in `last-applied.json`, and each apply that began has saved its state, and if there is neither a block nor
  an `errored.tfstate`. Damage or a missing line can only take proof away.
- `last-applied.json` also says that the attempt has a journal at all. The first versions didn't have one, so an attempt that is still marked as running
  in their file isn't repeated, whether or not the repo has hooks.

**Hooks and the journal.** During the server's applies and the plans before them, the stand-in comes first in Terragrunt's `PATH`, as `tofu`, and as
`terraform` if there is a real one. So a hook or a script that runs either of them is recorded too. The stand-in counts every command as an apply
unless it is known to change no state, and `init` with `-migrate-state` or `-force-copy` counts as well. Each such command
gets a record like a unit's apply, also during the plan. If its OpenTofu is killed, the record stays, no further unit is approved, and applies are
blocked, whether or not the hook goes on. An ordinary error of a command that OpenTofu itself would report a lost state for, or that only edits a
state, is no risk, such as `workspace new` for one that exists. After an error of any other command, `gruntled` assumes the worst.

A script can still get round this with an absolute path or a `PATH` of its own. So before anything runs, the server searches every file in the checkout
except Markdown for `before_hook`, `after_hook`, `error_hook` and `run_cmd`. If it finds one, the journal says `hidden` and never proves
anything, so a commit whose apply was killed isn't applied again. The same goes if the server had to interrupt the apply or stopped it at
`RUN_TIMEOUT`, because the hook can have been stopped before it saved a state. No block is added then, because nothing says that this has happened. A file that can't be read, a link
that leads out of the checkout and JSON that writes letters as escapes count like a hook.

Stacks do too, except for the simplest. A `unit` or `stack` block in any file other than a `terragrunt.stack.hcl` is enough. That file must
have nothing but plain `unit` blocks, each with a `source` on a line of its own that is a literal path to a directory in the checkout, relative or
after `${get_repo_root()}/`. Any other use of the words `unit`, `stack`, `source` or `include` in it, even in a comment, counts like a hook.

The search doesn't ask Terragrunt, because that would run some of these commands. A word that is only in a comment counts too, because the mistake is harmless.

What an external data source or a provider runs with an absolute path isn't found, nor what the operator's `TG_*` settings run.

After the plan and after the apply, an entry in the journal that began and wasn't saved adds a block, however the run ended.

**Leftover locks.** The owner of a lock proves nothing: whoever runs OpenTofu in the same container has the same `user@host`, and OpenTofu can wait for
their lock when it is killed. So a lock is only cleared if the killed apply is known to have held this very one. OpenTofu asks for approval only
while it holds the lock, but doesn't say its ID. So at that point, the stand-in finds it out with a `tofu force-unlock` for an ID that no lock has, which
fails and names the lock. If the owner is the run's `lock_identity`, the operation is an apply and it was created after this OpenTofu
started and before it first printed something, the ID goes into the journal before the approval.

OpenTofu prints something once it plans, so the last condition rules out someone in the same container who removes the lock by force during the plan and
takes it. Their lock would still be taken for OpenTofu's own if they do that between the lock and that first output. OpenTofu prints nothing while it reads
the state, so this takes as long as the storage needs for that.

The stand-in looks every 100 ms whether something was printed. If OpenTofu prints something before it takes the lock, such as a warning, its own lock looks
too new and its ID isn't recorded. Then the lock stays, like the others below.

The next server takes over the IDs of applies that hadn't saved their state yet. If no state was lost, those had not been approved. Before OpenTofu
starts for such a unit, the stand-in runs `tofu force-unlock` with exactly that ID, which does nothing if someone else has the lock by now. The
run's private log names each lock that was cleared. This leaves some locks behind, and then the apply fails and the log says so:

- One from before the question, while OpenTofu was still planning. Nobody can prove whose it is.
- One that OpenTofu took after it had printed something.
- Any on a backend other than `s3` with `use_lockfile`, or with a `dynamodb_table` too, or if the storage doesn't say within 30 seconds who holds it.
- One of an apply that may have lost its state, because the operator has to look first.

The operator removes such a lock in a checkout of their own, which [cli.md](cli.md#a-checkout-in-the-servers-container) explains. The server's checkout is gone once an attempt ends, and a later one
is only there while it runs. The clone is only read for that, and the lock's ID keeps the command from removing any other lock.

**What the run and its check say.** `not_planned` in `run.json` holds what is known about an apply that was interrupted. One that was stopped at
`RUN_TIMEOUT` can only have `killed_unsafely`. If the units were saved, they say more, and only `killed_unsafely` replaces what the check says about them:

| Value | Meaning | Check |
|---|---|---|
| `killed_early` | No unit was being applied yet. An apply that is stopped then says so too | `failure`, "Interrupted" |
| `killed_safely` | Something may have been applied, and every state is saved | `failure`, "Interrupted" |
| `killed_unsafely` | A state may not be saved | `failure`, "Interrupted, and a state may not be saved" |
| `killed_late` | Every unit was applied, but the end couldn't be saved | `success`, "Applied to every unit" |
| `result_lost` | Its end couldn't be saved, but the journal proves that every state is | `failure`, "The result is lost" |

A later attempt replaces the check on the same commit.

### Recovering from a blocked state

1. Open a shell in the runner container, and load the Terragrunt secrets from their files. `gruntled` gives them only to Terragrunt, so the shell
   lacks them.
2. Make a new directory in scratch, copy `errored.tfstate` there as `terraform.tfstate` and run `tofu state pull` in it. That
   decrypts the state if `TF_ENCRYPTION` is set. `TF_WORKSPACE` must be empty for this command.
3. Compare the serial with that of the stored state, from `terragrunt state pull` in the unit's directory. The checkout of an apply stays
   as long as there is a block. For the state of a plan, the operator makes a checkout from the clone. Continue only if the
   recovered one is higher and the lineage is the same. After a unit's first apply, nothing is stored. Then the lineage differs.
4. Push the recovered state with `terragrunt state push`. If the failed apply left its lock behind, remove that first with
   `terragrunt force-unlock`, once it is sure that nobody else is applying.
5. Delete the copy and `errored.tfstate`, and run `gruntled unblock`.
6. If the server's apply lost the state, push a new commit. The old one isn't applied again.

If the `errored.tfstate` is empty, damaged or missing, look for a printed state in the `.stderr` file of the block or in the
private log. If there is none, compare the real resources with the stored state, and import or delete what is missing there.

### When the runner breaks its own network

A MikroTik apply can cut the path to R2. The apply checkout is on a local volume, so `errored.tfstate` survives and the runner blocks further applies. If the host can't recover, use the CLI from a laptop.

### Local use

The laptop uses the same R2 state, so `use_lockfile` prevents a local apply from overlapping the app's. Pin the repo's `mise` versions to match the image: a newer OpenTofu could write state the image can't read.

## 10. Configuration

All variables use the `GRUNTLED_` prefix.

| Variable | Default | Purpose |
|---|---|---|
| `REPO` | required | `owner/name` |
| `GITHUB_APP_ID` | required | ID of the GitHub App. Its key is a secret, see section 8 |
| `BRANCH` | `main` | Branch to apply, and that PRs must target to be planned. Elsewhere, this document calls it `main` |
| `INFRA_PATHS` | `root.hcl,infrastructure/**` | Paths that trigger runs, separated by commas and relative to the root of the repo. `*` stands for part of a name and `**`, between slashes, for any number of directories. Braces, exclusions with `!` and `[!...]` aren't supported and stop the server at startup. `[^...]` is. The working directory always counts, see section 5 |
| `POLL_INTERVAL` | `1m` | GitHub polling |
| `PUBLIC_URL` | required by `serve` | Base URL for links. `ui` answers to this host too, see section 8. If the URL has a path, all its pages are under that path, and a reverse proxy has to pass the path on. `/healthz` stays where it is |
| `UI_ADDRESS` | `127.0.0.1:8080`, or `:8080` in the image | Where `gruntled ui` listens |
| `METRICS_ADDRESS` | `127.0.0.1:8081`, or `:8081` in the image | Where `gruntled serve` answers for metrics and health |
| `APPLY_ON_PUSH` | `false` | Apply when `main` changes. Only `true` and `false` are allowed |
| `APPLY_SCHEDULE` | empty | Cron schedule for full applies, see section 5 |
| `DRIFT_SCHEDULE` | empty | Cron schedule for drift checks |
| `DRIFT_ISSUE` | `false` | Keep one GitHub issue updated, see section 7. Needs `DRIFT_SCHEDULE` |
| `RUN_TIMEOUT` | `30m` | Limit for one attempt, see section 5. It must be longer than the longest apply. The CLI has no limit |
| `RETRY_MAX_ATTEMPTS` | `3` | Apply attempts, including the first |
| `RETRY_INITIAL_BACKOFF` | `1m` | First wait |
| `RETRY_MAX_BACKOFF` | `15m` | Longest wait |
| `RETAIN_APPLIES` | `90d` | How long to keep applies |
| `RETAIN_RUNS` | `30d` | How long to keep other runs |
| `HEARTBEAT_URL` | empty | Called with GET after each successful poll, see section 11, for at most 10 seconds. It never delays a poll |
| `SHUTDOWN_TIMEOUT` | `15m` | How long the server may take to stop. The container's stop timeout must be a minute longer, see section 9 |
| `SECRETS_DIR` | `/secrets` | Where secret files are read from |
| `RESULTS_DIR` | `/data/results` in the image, see section 4 | Where runs are saved |
| `SCRATCH_DIR` | `/scratch` in the image, see section 4 | Where saved plans and plan JSON are kept during a run |
| `WORK_DIR` | `/data/work` | Where the server keeps its clone and checkouts |
| `CACHE_DIR` | `/data/cache` | Where the server keeps providers |
| `STATE_DIR` | `/data/state`. For the CLI see section 4 | Where the server keeps its lock and what it has applied, and where the blocks are |
| `REQUESTS_DIR` | `/data/requests` | Where the UI asks the server for retries of plans. Both need the same one |
| `GITHUB_API_URL` | `https://api.github.com` | Lets tests use a fake GitHub |
| `GIT_URL` | from `REPO` | Lets tests use a local git remote |

The working directory, where Terragrunt runs, is always `infrastructure`. A setting for it doesn't exist yet.

Periods are a number of days, such as `90d`, or a duration such as `12h`. The latest run for each open PR is always kept, and so are
the other runs listed in section 4.

### Per repo

| Repo | Settings |
|---|---|
| `truenas-terraform` | `APPLY_ON_PUSH=true`, `DRIFT_SCHEDULE`, `INFRA_PATHS` adds `terraform/**` |
| `mikrotik-terraform` | `APPLY_ON_PUSH=true`, `DRIFT_SCHEDULE` |
| `cloud-terraform` | `APPLY_ON_PUSH=true`, `APPLY_SCHEDULE`, `INFRA_PATHS` adds `modules/**` |

### CLI

| Command | Exit code |
|---|---|
| `gruntled plan` | 0 when every unit planned, 1 otherwise |
| `gruntled apply` | 0 when every unit applied, 1 otherwise |
| `gruntled drift` | 0 clean, 2 drifted, 1 incomplete |
| `gruntled unblock` | 0 when applies can start, 1 otherwise |
| `gruntled ui` | 0 when stopped by a signal, 1 if it can't start |
| `gruntled health serve`, `gruntled health ui` | 0 if it is healthy, 1 otherwise |
| `gruntled version` | 0 when gruntled, Terragrunt and OpenTofu all gave a version, 1 otherwise |

`apply` takes no confirmation, like the server.

Wrong arguments, an interrupt and any other error also exit 1. Only a run whose status is `succeeded` can exit 0 or 2. `drift` prints its result above the risk level.

With retries, `apply` prints the result of every attempt, and its exit code is that of the last one.

`plan`, `apply` and `drift` print the full readable plan and any errors only when their standard output is an interactive
terminal, or when `--output full` is given. Otherwise they print only the public summary, so a pipe, a file, a CI log
and `docker run` without `-t` are safe without any setting. As an extra safeguard, the summary is also the default on a
terminal when `CI` has any value other than `false`. An empty `CI` counts as not set.

If a unit is `unknown` without an error of its own, such as after a syntax error in any unit, only the log says why. Full
output then ends with the last lines of the log and its path. Otherwise a message on standard error names the run whose
private log has the details, and nothing else.

## 11. UI and monitoring

### Pages

1. **Overview:** "Needs attention" first (blocked, failed or interrupted applies, drift, high-risk PRs), then open PRs, then recent runs.
2. **Run:** summary table, then each unit's plan or error, with destroys and replaces first.
3. **Runs:** all runs, filtered by kind and result.

Pages are rendered on the server from the result files. The only action is to retry the last plan of an open PR's newest commit, see "Retries of plans" in
section 5. It is an ordinary form, and is there only if the UI can write to `REQUESTS_DIR`. Anything else but GET and HEAD is refused.
`/healthz` answers 200 if the results can be read, and 503 if not.

How the pages behave:

- Colour never stands alone. Every status and count also has a word.
- Each plan, error and log has a button that copies what is shown of it. It needs JavaScript, and HTTPS or localhost.
- Plans open and close with `<details>`, and the filters submit as an ordinary form, so both work without JavaScript.
- Phones show only the units that need attention, and stack each row's badges and time under its title.
- The top of the overview shows, in this order: blocked applies, a server status that can't be read, a last apply that didn't succeed, "not converged" if only `status.json` says so, the last drift check, or the
  last apply if no drift check has run since. If it knows none of these, it says so.
- Units are grouped by directory. A directory that lies next to units, such as `services/dhcp`, belongs to its parent's group.
- Failed and unknown units come first, then blocked ones, then destroys and forgets, replacements, updates, and creates.
- The other change kinds, such as forget and import, are shown when there are any.
- Where changes are added up and some aren't known, the page says so next to the sum.
- A text that is missing and one that can't be read are different things, and the page says which it is.
- A PR that isn't planned doesn't need attention, even if it was planned before its target changed.
- A PR without infrastructure changes says so instead of waiting for a plan. A merge conflict needs attention and is called that,
  but counts as failed in the filter. The same goes for a commit that gruntled gave up on.
- A PR's plan names the units that the PR removes, because no unit's plan shows them.
- A PR with a plan that isn't complete needs attention too, because its risk is high.
- A run that isn't complete also shows the end of its private log.
- An apply shows the plan from just before it and labels it as that. If a unit couldn't be planned, the page says that what changed
  isn't known.
- Who holds a lock is only in a unit's error text. The `lock_identity` of a run isn't shown.
- A provisional unit doesn't name the unit it depends on, and a PR's run doesn't name the commit of `main` it was merged into.
- One plan or error is shown up to 1 MiB, and all of them on a page up to 16 MiB of HTML. The page says when something is left out.
- A connection that takes no more data for 2 minutes is cut off, so a slow reader gets the whole page. Operating systems accept data in
  large steps, though: macOS on both ends took none for 133 seconds from a reader of 2 kB/s. Below about 5 kB/s, a reader can be cut off.
- Only 2 pages are built at once, and others wait, because building one takes much more memory than sending it.
- The history says how long runs are kept only if a server has saved that, because nothing else deletes them.
- The history lists the newest 1,000 runs. Older ones still open from their links, and the overview looks through all runs for the
  last apply, the last drift check and the plans of open PRs.
- If the last successful poll was more than the poll interval plus 20 minutes ago, the header says that there is no news from it, whatever
  the last run says. "Applies blocked" comes before what is running.
- Times are in the time zone that `TZ` names, or UTC.

### Stack

- Go `html/template` renders every page, so values are escaped by default.
- [Tailwind CSS](https://tailwindcss.com) with [Basecoat](https://basecoatui.com) provides the styling. Basecoat's CSS is copied into the repo, and Tailwind's standalone program builds one stylesheet, so the app needs no Node.
- A small plain JavaScript file adds the theme switch, instant filtering and similar extras. Every page can be read and filtered without it.
- The stylesheet, script, icons and Geist fonts are embedded in the binary. Pages load nothing from other hosts.
- Light and dark themes follow the system until the reader picks one. Every page works at phone width.

`internal/ui/build-css.sh` downloads a fixed version of the standalone program, checks its checksum before every use and builds
the stylesheet. Tailwind looks for classes only in the templates and `app.js`, so Go code uses only classes that `app.css` defines,
and a test checks that every class has a rule. The script has checksums for Linux and macOS on both architectures. The stylesheet is committed, so `go build` alone gives
a complete binary, and neither the image nor a release build downloads Tailwind. CI builds it again and fails if it differs.

`internal/ui/css/basecoat` holds unchanged copies from Basecoat 1.5.2, and `internal/ui/icons` from Lucide 1.96.0. The licences of
everything included are embedded as well and served at `/assets/licenses.txt`.

A JavaScript framework such as React or Svelte would add a Node build and a JSON API to pages that mostly show finished results. Reconsider one if the UI needs live logs or much more interaction.

### Deleted units

Terragrunt's `run --all` can't see a removed unit, so its resources stay live. When a PR removes a unit, the comment and the check say "unit removed, resources not destroyed" and name it. A unit counts as removed when merging the PR deletes its `terragrunt.hcl`, or a stack's `terragrunt.stack.hcl`. So a unit that moves counts too, because its state may stay behind. A unit that only disappears from a stack's file isn't noticed, because no file of its own is deleted. Automatic destruction can be revisited after the repos are restructured.

### Metrics

The server answers `/metrics` in Prometheus' text format, and `/healthz`. All metrics are gauges.

| Metric | Use |
|---|---|
| `gruntled_last_successful_poll_timestamp_seconds` | App has stopped working, or `main` is gone |
| `gruntled_last_run_timestamp_seconds{kind,result}` | Schedules have stopped running |
| `gruntled_run_duration_seconds{kind}` | Slow runs |
| `gruntled_units{kind,status}` | Failed or blocked units |
| `gruntled_volume_full{volume}` | No new runs start |
| `gruntled_drift_state{state}` | Drifted, incomplete or not converged |
| `gruntled_apply_gave_up` | A commit was given up |
| `gruntled_apply_blocked` | Manual recovery needed |
| `gruntled_queue_length` | Work is piling up |

The kind `apply` and `gruntled_apply_gave_up` are left out if applying is turned off, because zeros would look as if all were well. For the same
reason, the kind `drift` is left out if the server neither applies nor checks for drift, and `gruntled_drift_state` without a drift schedule. `gruntled_apply_blocked` is always there,
because a hook of a plan can cause a block too, and is 1 if the blocks can't be read.

- `gruntled_drift_state` always has the states `clean`, `drifted`, `incomplete`, `not_converged` and `unknown`, and exactly one of them is 1.
  `unknown` is normal before the first check, while an apply is running, and after an apply until the next check. It is also `unknown` if
  `last-applied.json` can't be read. So `unknown` raises no alert, but too long without a check that worked does.
- `gruntled_apply_gave_up` is 1 from the moment a commit is given up, for whatever reason, until an apply succeeds or `main` goes back to what
  was applied last, or to a commit that is known to change no infrastructure files since, without anything missing. If a state may be lost, only an apply ends it. A restart doesn't change it. It is also 1 if `last-applied.json` can't be
  read, or can't be written at a first start, because nothing is applied then.
- `result` is `planned`, `failed`, `interrupted`, `not_finished` or `unknown` for a plan. The time is when the last saved run with that
  result ended, or started if its end isn't known.
- Each attempt of an apply is a run of its own, so the last apply is the last attempt. One whose state may not be saved counts as `failed`,
  or `interrupted`. One that didn't start because of a block is `blocked`, so it never hides when an apply last failed or was applied.
- Duration and units are those of the last run that is over, apart from interrupted and blocked ones. `status` is a unit status from section 6.
- `volume` is `work`, `cache`, `scratch` or `results`. A volume counts as full below the 1 MiB from section 5, and also if it can't be asked.
- A run that says it is running is `not_finished` if the server isn't running it. This shows up to 2 minutes after a restart, and only
  in the metrics: the UI can't know until another run has started. A run that someone starts with the CLI on the same results
  directory shows the same way until 5 minutes after it has ended.
- The queue length is the number of commits that wait for a plan to start. Each counts once, also while its download is under way, while it
  waits for another attempt, and while the server can't plan anything. A commit that gruntled gave up on, that changes no
  infrastructure files or that is never planned doesn't count, even if saving or posting that has failed so far. It is missing until GitHub has listed the PRs. A commit
  of `main` that has to be applied counts as well, also while it waits for another attempt or for the end of a block, and so does a
  drift check that is due.
- A poll is successful if it could list the PRs and, if applying or checking for drift is turned on, ask for the newest commit of `main`. The
  heartbeat and `polled_at` in `status.json` follow the same rule.
- The times and units come from the results directory, so they survive a restart. A time is 0 if there is none. For polls,
  that is long enough ago to raise an alert. For drift checks it isn't: the alert also needs a schedule that has existed for the whole period.
- One rule covers all ages, for the times in the metrics and for the periods after which runs are deleted. They stay right if the
  system's clock is changed after the server has noticed something. The server works out how long ago something was when it notices it, and from then on only time that really passes counts. A
  time in the metrics is now minus that age. Time during which the machine was suspended doesn't count.
- Runs that ended in the same second are ordered by their ID, and the newer one counts as the last.
- If the clock is ahead when the server starts, or when it notices a run, everything looks older than it is, and nothing can detect
  that. Runs can then be deleted although their period isn't over, apart from those that always stay.
- Something that is dated in the future when it is noticed counts as having just happened. For a run, the server works out the age
  again once that time has come, because the clock may have been behind. It never counts as younger than the time since the server
  noticed it. That is only in memory, so after a restart it
  counts from the restart. This concerns only runs, which are `unknown` if they are more than 5 minutes ahead. A last poll
  that is so far ahead counts as never.
- If any of a run's files can't be used, its result is `unknown`, even if it says that it failed. The duration and units are missing then,
  instead of those of an older run. Such a run is read again after 5 minutes at the earliest, and any other only once.
  If the runs can't be read at all, `/metrics` answers 503, so the metrics disappear.
- Requests at the same time share one answer. If that takes more than 10 seconds, for example because a volume hangs, they get 503 too.

`/healthz` on the server answers 200 as long as it keeps polling, whether or not GitHub answers. It answers 503 if no poll has
started for the longest wait between polls plus 20 minutes. GitHub being unavailable, a full volume and failed runs don't change it, because a
restart wouldn't help and could cut off a run.

Alert when applies are blocked, all attempts fail, drift is found, a drift check is incomplete, no drift check has worked for too long, no poll succeeds for 15 minutes, a volume is full, or the metrics disappear.
[`examples/prometheus-alerts.yml`](../examples/prometheus-alerts.yml) has a rule for each. "Not converged" has none of its own. While applying is on, the
apply is either tried again or given up, and that raises an alert. With applying off, only the alert that no drift check has worked for too long covers it. Alerts follow the existing Alertmanager route to Pushover.

Monitoring on the same host can't report that host's outage. `HEARTBEAT_URL` lets an outside service do that.

## 12. Build plan

Roll out each server phase in this order: `truenas-terraform` (2 units), `cloud-terraform`, then `mikrotik-terraform`, whose applies can cut the network.

### Phase 0: prepare the repos

No new code needed.

- Pin exact OpenTofu and Terragrunt versions in `.mise.toml`.
- Commit the four missing lock files (`dhcp/dmz`, `dhcp/utils`, `routing`, `kubernetes-home-ops-truenas`), with hashes for both macOS and Linux.
- Remove `init -upgrade`.
- Remove the stray `|| true` from the drift workflows.

**Done when:** drift is reported again, and plan and apply use the same provider versions.

### Phase 1: `gruntled plan`

- **First:** build the throwaway Terragrunt project described in section 13. Everything after this is tested against it.
- Run Terragrunt, read the report and plan JSON, classify, count and set the risk level.
- Print the full plan on a terminal and only the summary everywhere else.
- Build the image, and test it end to end at levels 1 and 2 (section 13).
- Test with small local units covering every row in section 6.
- Use it in the existing PR workflows in place of the Python script.

**Useful because:** PR plans are private by default, and results no longer depend on log text.
**Done when:** all three repos use it, and a deliberately failing unit is never shown as unchanged.

### Phase 2: `gruntled apply` and `gruntled drift`

- Add both commands, retries and `errored.tfstate` detection.
- Use them in the existing workflows, and delete the Python scripts.

**Useful because:** all three repos share one implementation, even without the server.
**Done when:** an interrupted apply reports failure although Terragrunt exits 0.

### Phase 3: R2 and encryption

Independent of the app. Do one repo at a time, starting with `truenas-terraform`.

1. Test locking and encrypted `dependency` outputs on a throwaway R2 bucket.
2. Back up the current state.
3. Move to R2 with `use_lockfile`, then confirm the plan shows no changes.
4. Set up the daily R2 to B2 copy.
5. Turn on encryption with the unencrypted fallback, apply every unit, then remove the fallback and set `enforced`.

**Useful because:** local and CI applies can no longer overlap.
**Done when:** two simultaneous applies can't both run, and a backup has been restored successfully.

### Phase 4: server for PR plans

- Polling, queue, GitHub check and comment, result storage, UI and basic metrics.
- Add a Compose example and the level 3 test stack (section 13).
- Deploy with `APPLY_ON_PUSH=false`, then remove the PR plan workflows.

**Useful because:** full plans become easy to review in private, with no apply risk.
**Done when:** every PR gets a check, including those without infrastructure changes.

### Phase 5: server applies

Needs phase 3.

- Apply on push and on a schedule, retries, shutdown, crash recovery and `unblock`.
- For each repo, disable the Actions apply workflow **before** setting `APPLY_ON_PUSH=true`.

**Useful because:** applies no longer depend on GitHub's scheduler.
**Done when:** killing the container mid-apply, failing a state save and rotating a key have all been tested on throwaway units.

### Phase 6: drift and alerts

- Drift schedule, optional issue, alert rules and heartbeat.
- Remove the drift workflows, leaving only linting in Actions.

**Done when:** a manual change raises an alert, and a failed drift check doesn't close the issue.

### Phase 7: optional extras

- LLM summary in the private UI, through any OpenAI-compatible endpoint. It is skipped when the model is offline, never delays a run and never affects the check.
- Gitea or Forgejo support.
- Handling for deleted units.

## 13. End-to-end testing

Tests run the real image in Docker with real Terragrunt and OpenTofu. Kubernetes isn't needed.

| Level | Setup | Proves | Needs from a person |
|---|---|---|---|
| 1. CLI | Throwaway units, local state | Classification, counts, provisional units, exit codes | Nothing |
| 2. State | Level 1 plus a `rustfs/rustfs` container as the S3 backend | Locking, encryption, failed state saves | Nothing |
| 3. Server | Level 2 plus a local git remote and a fake GitHub API | Polling, checks, comments, applies, drift, UI | Nothing |
| 4. Real GitHub | A throwaway repo and a test GitHub App | App permissions and how checks and comments look | Create the App |
| 5. Real repos | A clone of a real Terraform repo, **plan only** | Real providers, dependency graphs and plan sizes | Provide credentials |

### Throwaway project

A small Terragrunt project in `test/project/`, shaped like the real repos: a `root.hcl`, a shared `globals.hcl`, local
modules and nested units. It uses `terraform_data` and the `random` provider, so it touches nothing real but still
exercises provider downloads, lock files and the provider cache.

| Unit | Contents | Depends on |
|---|---|---|
| `network` | `random_pet`, `random_integer`, plain outputs | none |
| `secrets` | `random_password`, a sensitive output and the marker value | none |
| `database` | `random_id` and `terraform_data`, using mock outputs | `network`, `secrets` |
| `app/api`, `app/web` | One shared local module | `database` |
| `dns` | `terraform_data`, no mock outputs | `app/web` |
| `standalone` | Outputs only | none |

Tests copy the project to a temporary directory and then apply a named scenario to the copy:

- **Changes:** create, update, replace in both orders, destroy, import, forget, forget and create, move and output-only.
- **Failures:** a unit that fails to plan, one whose failure is ignored, one that fails partway through an apply, and a slow one to interrupt.
- **Repo changes:** edit `globals.hcl`, edit the shared module, add a unit, remove a unit, add a stack.
- **Drift:** change the stored state outside the project.

Each scenario is a directory in `test/scenarios/` holding its changes and an `expected.json`. `test/scenario.sh` applies
one to a copy, and `test/check.sh` checks them all using Terragrunt alone.

For levels 2 and 3, the same project uses the RustFS backend, chosen in the copy's `backend.hcl`. Level 3 pushes the copy to a
local git remote.

The fake GitHub API in `test/github/` accepts only what a GitHub App with a valid key could send, serves the git remote
over HTTP with the same tokens, and records every request so tests can search all of it.

**Done when:** a clean copy applies fully, a second plan shows no changes, and each scenario gives the expected counts or
failure using Terragrunt alone, before `gruntled` is involved.

### Running the levels

Levels 1 to 3 are self-contained: one command starts the containers, runs the tests and removes everything it created.
They also run in CI, all of them: on pull requests that change code, on Renovate's branches and on `main`. The paths that count as code are in
`.github/workflows/test.yml`. The linters run on every change. Level 3 must cover:

- A container killed mid-apply, one stopped normally mid-apply, and one that can't wait for the apply when it is stopped.
- A lock that a killed apply is proven to have held, and one that someone else in the same container took while the apply was running.
- A server that is killed while a hook runs a plain `tofu apply`, during the plan and during the apply, a hook whose OpenTofu is killed, and a stop during
  a hook that nothing records.
- A stop while the stand-in asks for the ID of its lock.
- A stop while an apply that has reached the time limit still can't save its state, with and without a hook in the repo.
- A second container on the same volume, and one that starts after another was killed.
- A plan that is outdated, and one that never ends.
- Retries of a plan, by a comment and in the UI, and a comment of someone who may not ask.
- A PR that crashes the server at each attempt, and one with links that would need more memory than the server has.
- A commit whose download needs more memory than the server has, and an outage of GitHub's downloads.
- A hook that leaves unsaved states, a commit that contains one, plans of other PRs while applies are blocked, and `unblock` after that.
- A PR that fills the volume, a hook that applies something and then fills it, so that the state is lost, one that leaves no space for `main`, and one whose log is larger than the volume, while others
  still get their plans.
- A first start, a push to `main` that is applied, and new plans of the open PRs after it.
- A failed state save on the server, what the UI, the metrics and the next commit's check say, then the recovery with the docs' own commands
  in the server's container, and `unblock`. The script finds each block of commands by the comment above it, such as `<!-- test: push-state -->`.
- A volume that is full when an apply ends.
- A server that is killed during an apply, started while GitHub is down, and unblocked before GitHub is back.
- A credential replaced while the server is running.
- A results volume without any space, and old runs that expire with and without GitHub.
- A lock held by someone else.
- A scheduled apply without a push, and drift checks before it that ignore what isn't applied yet.
- A server that is killed during a scheduled apply, with and without losing a state, and one that is stopped during a scheduled apply and during a
  drift check.
- A failed drift check while a drift issue is open.
- A sensitive marker value in the fixtures, which must never reach the fake GitHub API, container logs or public summary.

The files in `examples/` have no tests of their own.

Level 5 never applies and never posts to GitHub, and its output stays on the machine running it. So the first apply by
the server on each real repo remains the first true test of applying with that repo's providers.

## 14. Further decisions

These were settled after the first draft:

1. PRs are planned as merged into current `main`, not as the branch alone.
2. Every apply runs a plan first, which takes longer but gives counts and a private record.
3. Destroys make the check `neutral`, not `failure`.
4. Open PRs are planned again after `main` is applied.
5. A first start, or a lost volume, applies nothing until the next push or schedule.
6. Plans don't take the state lock.
