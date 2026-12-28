# Deploying the server

There are two basic examples, for one repo each: a file for [Docker Compose](../examples/compose.yaml), and values for the
[app-template](https://github.com/bjw-s-labs/helm-charts) Helm [chart](../examples/app-template-values.yaml).
[admin-ops](https://github.com/mirceanton/admin-ops/tree/main/apps/gruntled) is a real deployment for three repos on Kubernetes, with
a login, network policies and alerts.

**Both examples only plan pull requests.** `v0.2.0` can do that. [Applying](#turning-on-applies) and checking for drift need a newer release.

## Before you start

1. Create a [GitHub App](https://docs.github.com/en/apps/creating-github-apps) without a webhook, and install it on the repo. It needs these
   permissions: read *Metadata* and *Contents*, and write *Checks* and *Pull requests*. Write *Issues* only for `GRUNTLED_DRIFT_ISSUE`.
   Use an App of its own, because code in a pull request's plan runs next to its key.
2. Copy the example. Set `GRUNTLED_REPO`, `GRUNTLED_GITHUB_APP_ID` and `GRUNTLED_INFRA_PATHS` in it. A pull request that changes only
   files outside of `GRUNTLED_INFRA_PATHS` and `infrastructure/` passes without a plan, so name everything that your units read.
3. Create a directory for the secrets next to it, and keep it out of git:

   ```sh
   mkdir -m 700 secrets secrets/app secrets/terragrunt
   ```

   - `secrets/app/private-key.pem` is the private key of the App. Only the server itself uses it.
   - `secrets/terragrunt/` has one file for each environment variable that Terragrunt needs, such as `AWS_ACCESS_KEY_ID`, with the value as
     its content. **Terragrunt gets no other variables**, so it doesn't see one that you set for the container.

   The server reads them again before each run, so it needs no restart after a change.

## Docker Compose

Put the example next to `secrets/` as `compose.yaml`, and start it:

```sh
docker compose up --detach
```

The UI is at <http://localhost:8080>, and `docker compose logs server` says whether GitHub can be reached.

## Kubernetes

Create the two secrets, or let something like External Secrets do that. Then you don't need the `secrets` directory:

```sh
kubectl create secret generic gruntled-github-app --from-file=secrets/app
kubectl create secret generic gruntled-terragrunt --from-file=secrets/terragrunt
```

Install the chart with your copy of the values:

```sh
helm install gruntled oci://ghcr.io/bjw-s-labs/helm/app-template --version 5.5.2 --values app-template-values.yaml
```

The example has no service, so open the UI at <http://localhost:8080> with this:

```sh
kubectl port-forward deployment/gruntled 8080
```

## What to keep in mind

- **Ports:** neither the UI (`8080`) nor the port for metrics and health checks (`8081`) has a login, so neither may be reachable from outside.
  The UI shows every plan in full. The examples open it only to your own machine. To share it,
  put it [behind a proxy with a login](../README.md#private-ui). Port `8081` isn't published, but other containers on the same Docker network and other pods can reach it.
  Set `GRUNTLED_METRICS_ADDRESS` to `127.0.0.1:8081` if Prometheus doesn't need it.
- **One server for each volume and repo:** don't scale it, and keep the strategy `Recreate`. For another repo, make a second deployment with
  its own name, port, volume and secrets.
- **Stopping:** the container must get a minute more than `GRUNTLED_SHUTDOWN_TIMEOUT` (`15m`) to stop. That is `stop_grace_period` in Compose
  and `terminationGracePeriodSeconds` in Kubernetes. The server interrupts an apply a minute before `GRUNTLED_SHUTDOWN_TIMEOUT` is over, so if your longest apply
  takes more than 14 minutes, raise both.
- **Restarts:** keep the restart policy, or nothing starts the server again after a crash.
- **Memory:** don't set a tight limit, because Terragrunt runs many units at once. `/scratch` is in memory too, and needs more than 256 MiB of its own.
- **Disk:** start with 10 GB. Providers take the most: a large one, such as AWS, needs almost 1 GB for each version, and old versions stay until you delete
  them in `/data/cache/providers` while the server is stopped. If less than 256 MiB are free, each apply deletes the server's clone and downloads it again.
- **Monitoring:** see [the README](../README.md#server), which also links to example alert rules.

[Section 10 of the design](design.md#10-configuration) lists every setting with its default.

## Turning on applies

`v0.2.0` ignores the settings for this. You need a newer release, which also stops and recovers safely during an apply. If there is none
[yet](https://github.com/mirceanton/gruntled/releases), build the image yourself from `main`.

1. Turn off everything else that applies this repo, such as a workflow in GitHub Actions.
2. Set `mock_outputs_allowed_terraform_commands = ["plan"]` in every `dependency` with mocks. The README says [why](../README.md#applying), under "Mock values".
3. If the state is in S3-compatible storage, check that [it really locks](../README.md#where-blocks-are-kept).
4. If you use hooks or `run_cmd`, read what a [stop, a crash or the time limit](../README.md#server) means for them.
5. Set `GRUNTLED_RUN_TIMEOUT` (`30m`) higher than your longest apply takes.
6. Add this to the environment of the server, and start it again:

   ```yaml
   GRUNTLED_APPLY_ON_PUSH: "true"
   ```

The first start applies nothing. After that, each push to `main` that changes infrastructure files is applied **without asking**. `GRUNTLED_APPLY_SCHEDULE` and
`GRUNTLED_DRIFT_SCHEDULE` are in [the README](../README.md#server) as well.

## When applies are blocked

If a state may not have been saved, nothing is applied until you have [recovered it](../README.md#recovering-a-state). With the Compose example, `<container>` is
`gruntled` in all of those commands. On Kubernetes, use this instead of `docker exec -it <container> sh`:

```sh
kubectl exec -it deployment/gruntled --container serve -- sh
```

Then push a new commit.
