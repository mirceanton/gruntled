# Running gruntled yourself

How to run `gruntled plan`, `drift` and `apply` on a laptop or in CI, and what to do when a state can't be saved.

## Planning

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
[design](design.md#full-coverage) has the details.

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

## Applying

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

## Recovering a state

When OpenTofu can't save a state, for example because the storage fails during an apply, it leaves it in a file called
`errored.tfstate`. The run's private log and the private error text of the unit say where that is. Another apply would create the
same resources a second time, so `gruntled apply` refuses to start.

First make sure that the storage works again and that nobody else is applying. You need the same environment as the apply. A shell in the
server's container doesn't have it, so open one with `docker exec -it <container> sh` and load the secrets there:

<!-- test: load-secrets -->
```sh
for secret in "${GRUNTLED_SECRETS_DIR:-/secrets}"/terragrunt/*; do export "${secret##*/}=$(cat "$secret")"; done
```

Then, for each file, run this in the unit's directory. A server's apply has that in `/data/work/apply`, which stays until you run `gruntled unblock`:

<!-- test: recover-state -->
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

<!-- test: push-state -->
```sh
terragrunt state push "$dir/recovered.tfstate"
```

If this says that the state is locked, the failed apply couldn't release its own lock. Check that `Who` is the `lock_identity` in the
`run.json` of that run, remove the lock with `terragrunt force-unlock <ID>` and push again. At last, delete the files and allow
applies again, in the root of the repo:

<!-- test: finish-recovery -->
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

### A checkout in the server's container

The server keeps the checkout of an apply in `/data/work/apply`, but only while applies are blocked. At any other time, it deletes that as soon as
an attempt ends. So to look at a state or remove a lock, make a checkout of your own. This works at any time and doesn't disturb a running apply.
Open a shell and load the secrets [as above](#recovering-a-state), and then run this. `<commit>` is the one of the run, which the UI and its `run.json` show:

<!-- test: make-checkout -->
```sh
work=${GRUNTLED_WORK_DIR:-/data/work}
checkout=$(mktemp -d -p "$work")
git clone --quiet --shared --no-checkout "$work/repo.git" "$checkout"
git -C "$checkout" checkout --quiet <commit>
export TG_PROVIDER_CACHE_DIR="${GRUNTLED_CACHE_DIR:-/data/cache}/providers"   # what the server has downloaded already
cd "$checkout/infrastructure/<unit>"
```

Afterwards, delete the checkout, because the server doesn't:

<!-- test: delete-checkout -->
```sh
cd / && rm -r "$checkout"
```

**If git doesn't find the repo or the commit,** the server has deleted its clone to make space, and only fetches it again for the next plan or apply. Then
send it the files instead. Run this in a clone on your computer:

<!-- test: send-checkout -->
```sh
git archive <commit> | docker exec --interactive <container> sh -ec '
  checkout="${GRUNTLED_WORK_DIR:-/data/work}/sent"
  mkdir "$checkout"
  git init --quiet "$checkout"
  tar -x -C "$checkout"'
```

In the container's shell, use this in place of the first four lines above, and go on from there:

<!-- test: use-sent-checkout -->
```sh
checkout=${GRUNTLED_WORK_DIR:-/data/work}/sent
```

### Where blocks are kept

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
