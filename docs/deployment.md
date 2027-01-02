# Deploying the server

There are two basic examples, for one repo each: a file for [Docker Compose](../examples/compose.yaml), and values for the
[app-template](https://github.com/bjw-s-labs/helm-charts) Helm [chart](../examples/app-template-values.yaml).
[admin-ops](https://github.com/mirceanton/admin-ops/tree/main/apps/gruntled) is a real deployment for three repos on Kubernetes, with
a login, network policies and alerts.

**Both examples only plan pull requests**, until you [turn on applies](#turning-on-applies).

## Before you start

All units must be under `infrastructure/` in the repo. That can't be changed.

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

You need Docker 28 or newer, or others on your network may reach the UI. Put the example next to `secrets/` as `compose.yaml`, and start it:

```sh
docker compose up --detach
```

The UI is at <http://localhost:8080>. If GitHub can't be reached, `docker compose logs server` shows an error.

After a change in the file, such as a new version, run the same command again. `docker compose restart` ignores changes.

## Kubernetes

Create the two secrets, or let something like External Secrets do that. Then you don't need the `secrets` directory:

```sh
kubectl create secret generic gruntled-github-app --from-file=secrets/app
kubectl create secret generic gruntled-terragrunt --from-file=secrets/terragrunt
```

Install the chart with your copy of the values. After a change in them, such as a new version, run the same command with `upgrade` in place of `install`:

```sh
helm install gruntled oci://ghcr.io/bjw-s-labs/helm/app-template --version 5.5.2 --values app-template-values.yaml
```

The example has no service, so open the UI at <http://localhost:8080> with this:

```sh
kubectl port-forward deployment/gruntled 8080
```

## What to keep in mind

- **Ports:** neither the UI (`8080`) nor the port for metrics and health checks (`8081`) has a login, so neither may be reachable from outside.
  The UI shows every plan in full, and lets everyone plan open pull requests again. The examples open it only to your own machine. To share it,
  put it [behind a proxy with a login](server.md#private-ui). Port `8081` isn't published, but other containers on the same Docker network and other pods can reach it.
  Set `GRUNTLED_METRICS_ADDRESS` to `127.0.0.1:8081` if Prometheus doesn't need it.
- **One server for each volume and repo:** don't scale it, and keep the strategy `Recreate`. For another repo, make a second deployment with
  its own name, port, volume and secrets.
- **Stopping:** the container must get a minute more than `GRUNTLED_SHUTDOWN_TIMEOUT` (`15m`) to stop. That is `stop_grace_period` in Compose
  and `terminationGracePeriodSeconds` in Kubernetes. The server interrupts an apply a minute before `GRUNTLED_SHUTDOWN_TIMEOUT` is over, so if your longest apply
  takes more than 14 minutes, raise both.
- **Restarts:** keep the restart policy, or nothing starts the server again after a crash.
- **Memory:** don't set a tight limit, because Terragrunt runs many units at once. `/scratch` is in memory too, and needs more than 256 MiB of its own.
- **Disk:** start with 10 GB. Providers take the most: a large one, such as AWS, needs almost 1 GB for each version, and old versions stay until you
  [delete them](#deleting-old-providers). If less than 256 MiB are free, each apply deletes the server's clone and downloads it again.
- **Monitoring:** see [the server](server.md#server), which also links to example alert rules.

[Section 10 of the design](design.md#10-configuration) lists every setting with its default.

### Deleting old providers

The server must be stopped for this. It downloads what it needs again. With Compose:

```sh
docker compose stop server
docker compose run --rm --entrypoint sh prepare -c 'rm -r /data/cache/providers'
docker compose up --detach
```

On Kubernetes, scale the deployment to 0, delete `/data/cache/providers` from another pod that mounts the volume, and scale it back to 1.

## Turning on applies

This needs `v0.3.0` or newer.

1. Turn off everything else that applies this repo, such as a workflow in GitHub Actions.
2. Set `mock_outputs_allowed_terraform_commands = ["plan"]` in every `dependency` with mocks. [Applying](cli.md#applying) says why, under "Mock values".
3. If the state is in S3-compatible storage, check that [it really locks](cli.md#where-blocks-are-kept).
4. If you use hooks or `run_cmd`, read what a [stop, a crash or the time limit](server.md#server) means for them.
5. Set `GRUNTLED_RUN_TIMEOUT` (`30m`) higher than your longest apply takes.
6. Add this to the environment of the server. Then run `docker compose up --detach`, or `helm upgrade` with the arguments of the install:

   ```yaml
   GRUNTLED_APPLY_ON_PUSH: "true"
   ```

The first start applies nothing. After that, each push to `main` that changes infrastructure files is applied **without asking**. `GRUNTLED_APPLY_SCHEDULE` and
`GRUNTLED_DRIFT_SCHEDULE` are described [there](server.md#server) as well.

## When applies are blocked

If a state may not have been saved, nothing is applied until you have [recovered it](cli.md#recovering-a-state). With the Compose example, `<container>` is
`gruntled` in all of those commands. On Kubernetes, use this instead of `docker exec -it <container> sh`:

```sh
kubectl exec -it deployment/gruntled --container serve -- sh
```

Instead of `docker exec <container>`, use `kubectl exec deployment/gruntled --container serve --`, and where those pages pipe `git archive` into
`docker exec --interactive <container>`, use `kubectl exec -i deployment/gruntled --container serve --`, without `-t`.

Then push a new commit.
