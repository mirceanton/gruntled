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

`gruntled ui` shows saved runs in the browser: what needs attention, open pull requests, and every plan and error in full.

![The overview page of the private UI, with made-up runs](docs/images/overview.png)

A run shows every plan, riskiest first.

![The page of a pull request's plan in the private UI](docs/images/run.png)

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
- The URL can have a path, such as `https://gruntled.example.com/my-repo`, so that the UIs of several repos can share a host. Let
  the proxy pass the path on unchanged. Set the same URL for `serve`, which uses it for links.
- `GRUNTLED_UI_ADDRESS` changes where it listens, and `TZ`, such as `Europe/Bucharest`, the time zone it shows.
- `/healthz` is for health checks. In Docker, add `--health-cmd "gruntled health ui"`.

Nothing in the UI can change anything. The pages also work without JavaScript.

### PR Comments & Checks

The server plans each pull request that comes from a branch of the repo, targets the branch that it applies and changes
infrastructure files. It reports the result in one comment, which it updates
in place on each new commit, and in the check `gruntled plan` on the commit. Both show
only unit names, statuses, change counts, the risk level and a link to the full plan in the private UI.

![The comment that gruntled posts on a pull request](docs/images/pr-comment.png)

![The gruntled plan check of a commit on GitHub](docs/images/pr-check.png)

The check's result follows the plan:

| Check | When |
|---|---|
| Passed | Every unit was planned, and the risk is low or medium, or nothing changes |
| Neutral | Every unit was planned, but something is destroyed, replaced or forgotten, so the risk is high |
| Failed | Not every unit was planned |

A pull request that changes no infrastructure files gets a passing check without a plan. Forks are never planned, and
their check says so. With `GRUNTLED_APPLY_ON_PUSH=true`, the result of each apply shows as the check `gruntled apply` on
the commit.

### Server

[Deploying the server](docs/deployment.md) has examples for Docker Compose and Kubernetes. This is what the server does, and how to watch it:

- `GRUNTLED_METRICS_ADDRESS` is where it answers `/metrics` for Prometheus and `/healthz` for health checks: `127.0.0.1:8081`, or
  `:8081` in the image. Nothing private is served there, but there is no login either, so don't publish the port. The
  [design](docs/design.md#metrics) lists the metrics.
- `--health-cmd "gruntled health serve"` lets Docker check it. It is healthy as long as it keeps polling, even without GitHub, and
  while it stops and still finishes an apply.
- `GRUNTLED_APPLY_ON_PUSH=true` makes it apply when the branch changes.
  - At its first start, or if its volume was lost, it applies nothing and checks for drift. From then on it applies each push that
    changes infrastructure files, and shows the result as the check `gruntled apply` on the commit. Then it plans the open pull requests again.
  - A failed apply is tried again, as described under [Applying](#applying). A newer push replaces it.
  - One that takes longer than `GRUNTLED_RUN_TIMEOUT` (`30m`) is stopped and not tried again, because it would only take as long again. So
    set the limit higher than your longest apply. It covers the plan before the apply too. This also holds if the server is stopped or killed while
    that apply is still ending. The one exception is a kill at a time when `GRUNTLED_STATE_DIR` hasn't been writable since the limit, for example
    because the volume is full. Then the next server doesn't know about the limit and can apply the commit again.
  - When it is stopped, it lets a running apply finish. Set `GRUNTLED_SHUTDOWN_TIMEOUT` (`15m`) at least a minute above your longest
    apply, and the container's stop timeout a minute above that. One minute before `GRUNTLED_SHUTDOWN_TIMEOUT` is over, or after half of it if that is later, the server interrupts the apply so that OpenTofu can
    save its state. The next server applies the commit again, except with hooks, see below. A hook that ignores the interrupt is killed after about 30 seconds,
    and the stop takes that much longer. That is what the minute more for the container is for.
  - If it is killed during an apply, the next server applies the commit again only if every state is certainly saved, and gives up after 5 such
    crashes. Otherwise applies are blocked, or the log says that the commit isn't applied again, not even on a schedule. Then check the
    state and push a new commit.
  - **With hooks or `run_cmd`, that is never certain,** because a script can apply something without `gruntled` noticing. So if any file in
    the repo except Markdown contains `before_hook`, `after_hook`, `error_hook` or `run_cmd`, a commit whose apply was killed isn't applied again,
    not even if it was killed during the plan. The same goes if you stop the server and it has to interrupt the apply before it ends, and if an
    apply takes longer than `GRUNTLED_RUN_TIMEOUT`. An apply that finishes in time isn't affected. Stacks count like hooks too, unless their `terragrunt.stack.hcl` has only plain `unit` blocks with the path of a directory in the repo.
    Then check the states that your hooks change, for example in [a checkout of your own](#a-checkout-in-the-servers-container), and push a new commit.
  - **After a crash, you often have to remove a lock yourself.** The server clears one in S3 only if it knows for sure that the killed apply held
    this very one. In tests, that wasn't so in about a third of the crashes, mostly because the apply was still planning. The next apply then
    fails after 5 minutes, and the unit's private error says the `ID` of the lock and `Who` holds it. If that is the `lock_identity` in the
    `run.json` of the killed run and nobody else is applying, make [a checkout in the container](#a-checkout-in-the-servers-container) of the commit that
    the `run.json` names, and run this in the unit's directory there. The server can go on meanwhile. Push a new commit if the last attempt has failed:

    ```sh
    terragrunt force-unlock <ID>
    ```
  - Going back to an older commit counts as a new push, even if that commit was applied or given up before. Only
    one that may have lost a state has to wait until another commit was applied.
  - Changing `GRUNTLED_BRANCH` applies the new branch at once if its infrastructure files differ from what was applied last.
  - As long as the server can't apply at all, for example because a secret is missing or a volume is full, the commit gets no check. Only the
    log says why. The apply starts once that is solved.
  - Results that can't be posted are posted later, but only for the newest 20 applies. So after a long outage a check can be missing.
  - After a state that may not have been saved, nothing is applied until you have
    [recovered it](#recovering-a-state) in the server's container and run `gruntled unblock` there. The commit that lost the state
    isn't applied again, only the next one. The UI shows the block, and the metric `gruntled_apply_blocked` is 1.
- `GRUNTLED_APPLY_SCHEDULE`, such as `0 4 * * *`, applies the newest commit at fixed times, even if nothing has changed. It also works
  without `GRUNTLED_APPLY_ON_PUSH`.
  - It applies a commit again after all attempts have failed, but never one that may have lost a state.
  - A single apply that takes longer than `GRUNTLED_RUN_TIMEOUT` stops scheduled applies until the next push. The metric
    `gruntled_apply_gave_up` is 1 then. With hooks or `run_cmd`, only another commit starts them again, as above.
  - While applies are blocked, a scheduled apply waits. So `gruntled unblock` can start an apply right away.
  - A time that passes while the server isn't running is skipped. One that passes while it is busy or GitHub is down is made up for once, also while
    it finishes an apply before it stops. So is an apply that is interrupted because the server stops, or killed without losing a state.
- `GRUNTLED_DRIFT_SCHEDULE`, such as `0 */6 * * *`, checks for drift at fixed times. Both schedules are in the time zone of `TZ`, or UTC.
  - It compares with what the server applied last, so new commits don't count as drift. If the server applies nothing, it always compares with the
    newest commit, so a change that is merged but not applied yet shows up as drift.
  - If the last apply didn't succeed, the result is "not converged", and nothing is checked until an apply succeeds.
  - The metric `gruntled_drift_state` has the result.
  - `GRUNTLED_DRIFT_ISSUE=true` also keeps one GitHub issue about it. The App needs the permission to write issues for that. Only a check
    that covers every unit and finds nothing closes the issue.
  - Two servers for the same repo share that issue, so turn it on for only one of them.
  - A check that is running when the server stops is cancelled, and the next server repeats it.
- `GRUNTLED_HEARTBEAT_URL` is called after each poll that worked, so that an outside service notices when the server or its whole machine is
  down. If the server applies or checks for drift, a poll also fails when `GRUNTLED_BRANCH` can't be found, for example after it was renamed.
  The address is never logged.
- [`examples/prometheus-alerts.yml`](examples/prometheus-alerts.yml) has alert rules for all of this.
- `GRUNTLED_RETAIN_APPLIES` (`90d`) and `GRUNTLED_RETAIN_RUNS` (`30d`) say how long applies and other runs are kept. The last run of
  each kind with each result always stays, and so does that of each open pull request. So does an apply that never said how it
  ended, because someone may be running it with `gruntled apply`.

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
| `GRUNTLED_STATE_DIR` | `/data/state`, CLI: `infrastructure/.gruntled` | Where blocks are kept, and what the server has applied |
| `GRUNTLED_GITHUB_API_URL` | `https://api.github.com` | For tests with a fake GitHub |
| `GRUNTLED_GIT_URL` | from `GRUNTLED_REPO` | For tests with a local git remote |
| `TZ` | `UTC` | Time zone of the schedules and the UI |

## Installation

Pick a version from the [releases](https://github.com/mirceanton/gruntled/releases).

**Image**, for amd64 and arm64. It includes Terragrunt, OpenTofu and git:

```sh
docker pull ghcr.io/mirceanton/gruntled:<version>
```

**Binary**, for Linux on `amd64` and `arm64`, and for Intel Macs (`darwin_amd64`). It needs Terragrunt and OpenTofu on your
`PATH`, ideally the versions that the image has:

```sh
curl -fLo gruntled https://github.com/mirceanton/gruntled/releases/download/<version>/gruntled_linux_amd64
chmod +x gruntled
sudo mkdir -p /usr/local/bin
sudo mv gruntled /usr/local/bin/
```

On a Mac with Apple silicon, use the image or build the binary with Go, which puts it in `$(go env GOPATH)/bin` by default:

```sh
go install -ldflags "-X main.version=<version>" github.com/mirceanton/gruntled@<version>
```

`gruntled version` shows the versions of gruntled, Terragrunt and OpenTofu.

To try it without a release, build the image with `docker build --tag ghcr.io/mirceanton/gruntled:dev .` and use `dev` as
the version.

## Local Operations

### Planning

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
such as `-target` or `-refresh=false`, is reported as unknown. So is a unit that Terragrunt or
`gruntled` skips, for example because it is behind a link to a directory or its file is called `terragrunt.hcl.json`. The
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

### Applying

`gruntled apply` plans every unit for the record, and then applies them all in the order of their dependencies. **It doesn't ask
for confirmation.** The apply never uses the plans, because those can contain mock values.

```sh
docker run --rm -it --stop-timeout 900 --tmpfs /scratch --volume "$PWD:/repo" --volume gruntled-cache:/root/.cache \
  --volume "$HOME/.local/state/gruntled:/data/results" ghcr.io/mirceanton/gruntled:<version> apply
```

| Status | Meaning |
|---|---|
| `applied` | The whole unit was applied |
| `failed` | The apply failed, was interrupted or was refused. Part of the unit may have been applied |
| `blocked` | Not applied, because a unit it depends on failed |
| `unknown` | Nobody knows. For example, Terragrunt didn't report it, or its configuration ignored an error |

It exits 0 only if every unit was applied. Otherwise fix the cause and run it again,
which applies the rest. The counts are labelled "planned", because they come from the plan before the apply.

- **Interrupting it:** press Ctrl-C once and wait. OpenTofu gets all the time it needs to save its state, and more signals don't
  speed it up. Don't kill `gruntled`. Docker does that 10 seconds after `docker stop`, unless you set `--stop-timeout`.
- **If it never stops:** a provider or the storage of the state may hang, and `gruntled` waits for them without a limit. Find the
  provider's process with `docker exec <container> ps`, its name starts with `terraform-provider-`, and kill only that one with
  `docker exec <container> kill -9 <pid>`. OpenTofu then saves the finished resources and releases the lock. The resource that the
  provider was working on may exist without being in the state, so look for it and import or delete it. If OpenTofu itself hangs
  while it saves the state, all that is left is to kill it. That can lose everything it has done since its last save and leaves the
  lock behind, so compare the real resources with the state before you remove the lock with `terragrunt force-unlock`.
- **Locks:** an apply waits up to 5 minutes for a state that someone else has locked, and then fails. The private error text of
  the unit says who holds the lock. If it says that the state couldn't be locked, look for the cause there, such as missing access.
- **Retries:** if an apply fails, `gruntled` waits a minute and tries again, then waits two. `GRUNTLED_RETRY_MAX_ATTEMPTS` (`3`,
  including the first), `GRUNTLED_RETRY_INITIAL_BACKOFF` (`1m`) and `GRUNTLED_RETRY_MAX_BACKOFF` (`15m`) change that. The wait
  doubles each time up to the longest one. Set the attempts to `1` for no retries. Each attempt is saved as a run of its own.
- **Unsaved state:** if OpenTofu can't save a state, or may not have saved it, `gruntled` doesn't try again and refuses every later
  apply until you [recover the state](#recovering-a-state).
- **Downloads:** unless every unit was applied, they stay in `infrastructure/.terragrunt-cache/gruntled-apply-*`. Look for an
  `errored.tfstate` before you delete them, above all if `gruntled` was killed. `gruntled` refuses to apply as long as there is
  one. In CI, everything in the checkout is usually gone after the job, and with it an unsaved state. So keep the checkout, or at
  least that directory and `infrastructure/.gruntled`, in a private place when an apply fails.
- **Confirmation in the log:** the private log shows OpenTofu asking for approval. `gruntled` answers that itself, after it has checked
  once more that no other apply has just failed to save its state.
- **Refused units:** each unit needs a backend that keeps its state outside Terragrunt's cache, in the selected workspace too. It
  can't be applied with arguments such as `-target`, `-destroy` or `-lock=false`.
- **Hooks and provisioners:** if a hook runs OpenTofu itself, an interrupt can kill that before it has saved its state. Processes
  that a provisioner leaves in the background are killed when its unit's apply ends.
- **Mock values:** a unit is refused if Terragrunt would fill in any of its `mock_outputs` during the apply, because a real output
  is missing, or because of `skip_outputs` or `enabled = false`. That is so even if the unit doesn't use the value. If it needs
  none, leave `apply` out of `mock_outputs_allowed_terraform_commands` or remove the mocks, for example with
  `try(dependency.x.outputs.y, null)`. With `enabled = false` Terragrunt ignores that list, so enable the block or remove its mocks. Mocks aren't allowed at all for an apply in a `dependency` with an `expansion` block.
- **Mock values that `gruntled` can't see:** if a unit's `locals` keep only a part of a configuration that they read, such as
  `read_terragrunt_config(...).inputs` or a block's `.outputs`, its mocks can be applied unnoticed. Keep the whole configuration or
  block, unchanged, or set the block's `mock_outputs_allowed_terraform_commands` to a list without `apply`, such as `["plan"]`. An
  empty list allows every command, and with `enabled = false` no list helps.

### Recovering a State

When OpenTofu can't save a state, for example because the storage fails during an apply, it leaves it in a file called
`errored.tfstate`. The run's private log and the private error text of the unit say where that is. Another apply would create the
same resources a second time, so `gruntled apply` refuses to start.

First make sure that the storage works again and that nobody else is applying. You need the same environment as the apply. A shell in the
server's container doesn't have it, so open one with `docker exec -it <container> sh` and load the secrets there:

```sh
for secret in "${GRUNTLED_SECRETS_DIR:-/secrets}"/terragrunt/*; do export "${secret##*/}=$(cat "$secret")"; done
```

Then, for each file, run this in the unit's directory. A server's apply has that in `/data/work/apply`, which stays until you run `gruntled unblock`:

```sh
file=<absolute path of the errored.tfstate>
dir=$(mktemp -d)   # in the container: mktemp -d -p /scratch. The state in it isn't encrypted

# Decrypt a copy. This does no harm if the state isn't encrypted. TF_WORKSPACE must be empty for this command only.
cp "$file" "$dir/terraform.tfstate"
(cd "$dir" && TF_WORKSPACE= tofu state pull >recovered.tfstate)

# Compare it with the stored state.
terragrunt state pull >"$dir/stored.tfstate"
grep -oE '"(serial|lineage)": *[^,]*' "$dir/recovered.tfstate" "$dir/stored.tfstate"
```

This decrypts what `TF_ENCRYPTION` encrypted. If the encryption is set in the unit's `.tf` files or generated by Terragrunt, put
the `terraform { encryption { ... } }` block into a `.tf` file in `$dir` before the `tofu state pull`, with every variable that it uses.

`recovered.tfstate` must not be empty. Continue only if it has the higher `serial` and the same `lineage` as the stored state.
After a unit's first apply nothing is stored yet. The stored state then has no `resources` and another `lineage`, which is fine.
Then save it:

```sh
terragrunt state push "$dir/recovered.tfstate"
```

If this says that the state is locked, the failed apply couldn't release its own lock. Check that `Who` is the `lock_identity` in the
`run.json` of that run, remove the lock with `terragrunt force-unlock <ID>` and push again. At last, delete the files and allow
applies again, in the root of the repo:

```sh
rm -r "$dir" "$file"
gruntled unblock
```

**If the file is empty or damaged, or if there is none,** OpenTofu couldn't write it, for example because the disk was full. It has
probably printed the state instead. The error text names two files, `*.stdout` and `*.stderr`, that hold what it printed. The log
has the same, but with more in front of each line. The state is the line in the `.stderr` file that starts with `{`. Use this in place
of the `cp` above, and go on from there:

```sh
printed=<absolute path of the .stderr file>
grep '^{' "$printed" | grep -v '^{"@' >"$dir/terraform.tfstate"
```

With `TF_LOG=json`, OpenTofu's log is in the same file, and all of its lines start with `{"@`. The second `grep` leaves them out.
`gruntled unblock` doesn't tell them from a state and refuses as long as the file exists. If the command finds nothing, no state was
printed. Then delete the file, and go on like without a printed state below.

If the line is cut off, `tofu` can't read it, and what follows below is all that is left. At the end, delete the `.stderr` file too.
Don't delete anything before you have looked at both files and the log.

**If the server moved the file,** it is in `/data/work/unsaved-state`, because a hook in a pull request's plan applied something. The
`about.txt` next to it says which pull request that was and where the file was. Run the commands above in that directory of
[your own checkout](#a-checkout-in-the-servers-container) of the pull request's commit. An empty file in a directory called `not-kept` stands for files that were too large or too many to keep.

**If nothing printed a state either,** something killed OpenTofu or `gruntled`, or OpenTofu couldn't create the file although it says that
it did. Compare the real resources with the stored state,
and import or delete what is missing there. If a server's plan was to blame, its checkout is gone, so [make your own](#a-checkout-in-the-servers-container). Then run `gruntled unblock`.

**A server doesn't apply the commit that lost the state again,** not even after `gruntled unblock`. Look at the result, then push a new commit.
It can be empty, and everything that is left is applied with it. A commit that was only held back by the block is applied without that.

`gruntled unblock` refuses as long as there is an `errored.tfstate` or a `.stderr` file with a printed state, or with a part of one. On a terminal, it
lists those that are left. In a container of the server, run it with `docker exec <container> gruntled unblock`.

#### A checkout in the server's container

The server keeps the checkout of an apply in `/data/work/apply`, but only while applies are blocked. At any other time, it deletes that as soon as
an attempt ends. So to look at a state or remove a lock, make a checkout of your own. This works at any time and doesn't disturb a running apply.
Open a shell and load the secrets [as above](#recovering-a-state), and then run this. `<commit>` is the one of the run, which the UI and its `run.json` show:

```sh
work=${GRUNTLED_WORK_DIR:-/data/work}
checkout=$(mktemp -d -p "$work")
git clone --quiet --shared --no-checkout "$work/repo.git" "$checkout"
git -C "$checkout" checkout --quiet <commit>
export TG_PROVIDER_CACHE_DIR="${GRUNTLED_CACHE_DIR:-/data/cache}/providers"   # what the server has downloaded already
cd "$checkout/infrastructure/<unit>"
```

Afterwards, delete the checkout, because the server doesn't:

```sh
cd / && rm -r "$checkout"
```

**If git doesn't find the repo or the commit,** the server has deleted its clone to make space, and only fetches it again for the next plan or apply. Then
send it the files instead. Run this in a clone on your computer:

```sh
git archive <commit> | docker exec --interactive <container> sh -ec '
  checkout="${GRUNTLED_WORK_DIR:-/data/work}/sent"
  mkdir "$checkout"
  git init --quiet "$checkout"
  tar -x -C "$checkout"'
```

In the container's shell, use this in place of the first four lines above, and go on from there:

```sh
checkout=${GRUNTLED_WORK_DIR:-/data/work}/sent
```

#### Where blocks are kept

`gruntled` records each apply of a unit right before OpenTofu changes anything, and deletes the record once the state is saved. So
the next apply is refused if `gruntled`, its container or the machine is killed in between, even if no state was lost.
A server also writes `apply-journal` there, which proves after a crash that every state was saved. Don't edit or delete it.

The records are in `infrastructure/.gruntled/`, which git ignores, or in `GRUNTLED_STATE_DIR` if you set that. Give each repo its own.

- **Changing `GRUNTLED_STATE_DIR` hides the blocks in the old directory.** `gruntled unblock` says where it looked. If the variable
  isn't set, it looks in `/data/state` too, where the server keeps its blocks.
- **Records are only seen by applies that use the same directory.** An apply from another checkout or machine only waits for the
  lock of the state. If the failed apply could release that, nothing stops the other one. Look for a private error about an
  unsaved state before you apply from somewhere else.
- **In CI,** set `GRUNTLED_STATE_DIR` to a private directory that outlives the job, because the checkout usually doesn't.
- **If a record is damaged, or its checkout is gone or was replaced,** `gruntled unblock` refuses and names the record on a terminal. It
  recognises a checkout by a file in `infrastructure/.gruntled/`, which a new clone or `git clean -x` doesn't leave there. So with a
  `GRUNTLED_STATE_DIR` that outlives CI jobs, a later job can't clear the block. Run it where the apply ran if you can.
  Otherwise make sure that every state is saved, and delete that `.json` file by hand.
- **Copies of a checkout count as the same one,** because a copy can't be told from a checkout that was moved. So `gruntled unblock` in
  a copy without the `errored.tfstate` can clear the block of the original. Run it where the apply ran, and don't build
  `infrastructure/.gruntled/` into images: every container would count as the same checkout. Add it to `.dockerignore`.
- **On a full disk,** 8 MiB for each apply are reserved for what OpenTofu prints, and no apply starts with less than 16 MiB left after that. The
  reservation needs Linux and a file system such as ext4, XFS, Btrfs or tmpfs. If the state is larger, or the disk itself fails, a
  state can still be lost. Its unit is blocked even then.
- **Don't run `gruntled apply` or `gruntled unblock` on the host while a container is applying,** or the other way round. On Docker
  Desktop, neither sees that the other is still running. So an apply can be refused as blocked although nothing is lost, and two
  applies of a state that isn't locked aren't kept apart.
- **If the backend doesn't lock the state,** such as S3 without `use_lockfile`, an apply fails for each unit that another one is applying
  at the same time, and is retried with a new plan. This only works for applies that use the same directory for their records.
- **With S3-compatible storage, `use_lockfile` only works if the storage enforces conditional writes.** If it ignores them, every
  apply gets the lock, and applies that overlap can create resources twice. `gruntled` can't notice that. Check it once, with a bucket
  where a file called `gruntled-lock-check` may be created and deleted, and `endpoint`, `region` and `bucket` set to yours:

  ```sh
  check() {
    curl --silent --output /dev/null --write-out '%{http_code}\n' --aws-sigv4 "aws:amz:${region}:s3" "$@" \
      --config <(printf 'user = "%s:%s"\n' "$AWS_ACCESS_KEY_ID" "$AWS_SECRET_ACCESS_KEY") "$endpoint/$bucket/gruntled-lock-check"
  }
  check --request PUT --header 'If-None-Match: *' --data x   # must print 200
  check --request PUT --header 'If-None-Match: *' --data x   # must print 412
  check --request DELETE
  ```

  If the second line is 200 too, the storage doesn't lock. Never let two applies overlap then.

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

- [Deploying the server](docs/deployment.md)
- [Design](docs/design.md), including the [build plan](docs/design.md#12-build-plan)

## License

[MIT](LICENSE)
