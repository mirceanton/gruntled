# The server and the UI

[Deploying the server](deployment.md) has examples for Docker Compose and Kubernetes. The [README](../README.md#environment-variables)
lists the environment variables.

## Server

- **Planning a commit again:** if a plan failed for a reason outside of the pull request, such as a timeout of a provider, comment `/gruntled-retry` on the
  pull request. That must be the first line, and the author must be able to push to the repo. The server finds the comment at its next poll, and the
  result gets a check of its own. The [private UI](#private-ui) can have a button for the same. Only the newest commit can be retried, and not while it waits
  for a plan. One that may have left a state that isn't saved is never planned again.
- `GRUNTLED_METRICS_ADDRESS` is where it answers `/metrics` for Prometheus and `/healthz` for health checks: `127.0.0.1:8081`, or
  `:8081` in the image. Nothing private is served there, but there is no login either, so don't publish the port. The
  [design](design.md#metrics) lists the metrics.
- `--health-cmd "gruntled health serve"` lets Docker check it. It is healthy as long as it keeps polling, even without GitHub, and
  while it stops and still finishes an apply.
- `GRUNTLED_APPLY_ON_PUSH=true` makes it apply when the branch changes.
  - At its first start, or if its volume was lost, it applies nothing and checks for drift. From then on it applies each push that
    changes infrastructure files, and shows the result as the check `gruntled apply` on the commit. Then it plans the open pull requests again.
  - A failed apply is tried again, as described under [Applying](cli.md#applying). A newer push replaces it.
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
    Then check the states that your hooks change, for example in [a checkout of your own](cli.md#a-checkout-in-the-servers-container), and push a new commit.
  - **After a crash, you often have to remove a lock yourself.** The server clears one in S3 only if it knows for sure that the killed apply held
    this very one. In tests, that wasn't so in about a third of the crashes, mostly because the apply was still planning. The next apply then
    fails after 5 minutes, and the unit's private error says the `ID` of the lock and `Who` holds it. If that is the `lock_identity` in the
    `run.json` of the killed run and nobody else is applying, make [a checkout in the container](cli.md#a-checkout-in-the-servers-container) of the commit that
    the `run.json` names, and run this in the unit's directory there. The server can go on meanwhile. Push a new commit if the last attempt has failed:

    <!-- test: remove-lock -->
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
    [recovered it](cli.md#recovering-a-state) in the server's container and run `gruntled unblock` there. The commit that lost the state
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
- [`examples/prometheus-alerts.yml`](../examples/prometheus-alerts.yml) has alert rules for all of this.
- `GRUNTLED_RETAIN_APPLIES` (`90d`) and `GRUNTLED_RETAIN_RUNS` (`30d`) say how long applies and other runs are kept. The last run of
  each kind with each result always stays, and so does that of each open pull request. So does an apply that never said how it
  ended, because someone may be running it with `gruntled apply`.

## Private UI

> [!WARNING]
> **The UI has no login of its own.** Everyone who can reach its port can read every plan, including values that a provider
> forgot to mark as sensitive. Publish it on `127.0.0.1` only, as below, or put it behind a reverse proxy that asks for a login
> and is the only one that can reach it.

```sh
docker run --rm --read-only --publish 127.0.0.1:8080:8080 \
  --volume "$HOME/.local/state/gruntled:/data/results:ro" ghcr.io/mirceanton/gruntled:<version> ui
```

Then open <http://localhost:8080>. With the binary, run `gruntled ui`, which listens on `127.0.0.1:8080` only.

- Give the container nothing but the results, read-only, and the directory below. It needs no secrets, and refuses to start if it finds the server's.
- For the button **Retry** on the last plan of each open pull request, mount the server's `/data/requests` as well, writable. The [examples](deployment.md) do that.
  Without it the UI can't change anything. `GRUNTLED_REQUESTS_DIR` changes the path, and must lead to the same directory for both.
- Behind a reverse proxy, set `GRUNTLED_PUBLIC_URL` to the URL that readers open, such as `https://gruntled.example.com`, and
  let the proxy pass on the `Host` header. Under any other name than that, `localhost` or an IP address, the UI refuses to
  answer, because a website could otherwise read it through your browser.
- The URL can have a path, such as `https://gruntled.example.com/my-repo`, so that the UIs of several repos can share a host. Let
  the proxy pass the path on unchanged. Set the same URL for `serve`, which uses it for links.
- `GRUNTLED_UI_ADDRESS` changes where it listens, and `TZ`, such as `Europe/Bucharest`, the time zone it shows.
- `/healthz` is for health checks. In Docker, add `--health-cmd "gruntled health ui"`.

Apart from that button, nothing in the UI can change anything. The pages also work without JavaScript, except for the buttons that copy a plan, an error or a log.
