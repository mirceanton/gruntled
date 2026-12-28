#!/usr/bin/env bash
# Renders the example values with the chart, the way the docs install it, and checks the result: against the schemas of Kubernetes, and that
# it still has what gruntled needs. Needs only Docker, and the internet for the chart and the schemas.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=test/common.sh
source "$root/test/common.sh"
remove_on_exit helm kubeconform yq jq

helm=alpine/helm:4.3.3@sha256:7a67b35df96f2ebc295072d4748a82853224c8ea70eed5aaddc107482d0589ba
kubeconform=ghcr.io/yannh/kubeconform:v0.8.0@sha256:faffaf43f95aa6425306e1ab8d6fcad72acb9049158f38e574c085ea1ec0f64e
yq=mikefarah/yq:4.55.1@sha256:fa87b3ad7c976c0bed64906caf15d7038da29b47d70259a613aa7694de6dc71b
jq=ghcr.io/jqlang/jq:1.8.1@sha256:4f34c6d23f4b1372ac789752cc955dc67c2ae177eb1b5860b75cdc5091ce6f91

# The docs have the version of the chart.
command=$(documented "$root/docs/deployment.md" '## Kubernetes' 2)
if [[ $command != "helm install gruntled "*" --values app-template-values.yaml" ]]; then
  echo "FAIL: this isn't how the docs install the chart any more: $command" >&2
  exit 1
fi
read -ra arguments <<<"${command#helm install }"
manifests=$(docker run --rm --name "${prefix}helm" --volume "$root/examples:/examples:ro" --workdir /examples "$helm" \
  template "${arguments[@]}")

docker run --rm --interactive --name "${prefix}kubeconform" "$kubeconform" -strict -summary -kubernetes-version 1.34.0 <<<"$manifests"

# One line for each thing that gruntled needs or that must stay as it is. A mount says the volume, the path, the subPath and whether it is read-only.
# shellcheck disable=SC2016 # These are jq's variables.
got=$(docker run --rm --interactive --name "${prefix}yq" "$yq" --output-format json <<<"$manifests" |
  docker run --rm --interactive --name "${prefix}jq" "$jq" --slurp --raw-output '
  map(select(. != null)) as $all | ($all[] | select(.kind == "Deployment") | .spec as $deployment | .spec.template.spec as $pod |
  "kinds: " + ([$all[].kind] | sort | join(" ")),
  "servers: " + ($deployment.replicas | tostring) + " " + $deployment.strategy.type,
  "seconds to stop: " + ($pod.terminationGracePeriodSeconds | tostring),
  "host network: " + ($pod.hostNetwork | tostring),
  "user: " + ($pod.securityContext | "\(.runAsUser) \(.runAsGroup) \(.fsGroup) \(.runAsNonRoot)"),
  "images: " + ([$pod.initContainers[], $pod.containers[] | .image] | unique | length | tostring),
  "kept: " + ([$all[] | select(.kind == "PersistentVolumeClaim") | .metadata.annotations["helm.sh/resource-policy"]] | join(" ")),
  "volume: " + ([$pod.volumes[] | select(has("persistentVolumeClaim")) | .name + "=" + .persistentVolumeClaim.claimName] | join(" ")),
  "in memory: " + ([$pod.volumes[] | select(.emptyDir.medium == "Memory") | .name + "=" + .emptyDir.sizeLimit] | join(" ")),
  "secrets: " + ([$pod.volumes[] | select(has("secret")) | .name + "=" + .secret.secretName] | sort | join(" ")),
  "first: " + ([$pod.initContainers[].command | join(" ")] | join(", ")),
  ($pod.initContainers[], $pod.containers[] |
    .name + " runs: " + (.args // [] | join(" ")),
    .name + " settings: " + ([.env[]?.name] | sort | join(" ")),
    .name + " values: " + ([.env[]? | select(.name == "GRUNTLED_UI_ADDRESS" or .name == "HOME") | .value] | join(" ")),
    .name + " security: " + (.securityContext | "\(.allowPrivilegeEscalation) \(.readOnlyRootFilesystem) \(.capabilities.drop)"),
    .name + " mounts: " + ([.volumeMounts[] | .name + "=" + .mountPath + ":" + (.subPath // "") + ":" + (.readOnly // false | tostring)] | sort | join(" ")),
    .name + " alive: " + (.livenessProbe.exec.command // [] | join(" ")),
    .name + " ready: " + (.readinessProbe.exec.command // [] | join(" ")),
    .name + " limits: " + (.resources.limits // {} | keys | join(" ")))) | sub(" +$"; "")')
# The user must be able to write to the volume and to HOME. In scratch, 256 MiB must be free for an apply. It only plans. Nothing but kubectl port-forward can reach the UI, because there is no service and it listens on 127.0.0.1. The time to stop is
# one minute more than the 15 of GRUNTLED_SHUTDOWN_TIMEOUT.
want='kinds: Deployment PersistentVolumeClaim
servers: 1 Recreate
seconds to stop: 960
host network: false
user: 1000 1000 1000 true
images: 1
kept: keep
volume: data=gruntled
in memory: scratch=512Mi
secrets: github-app=gruntled-github-app terragrunt=gruntled-terragrunt
first: mkdir -p /data/results
results runs:
results settings:
results values:
results security: false true ["ALL"]
results mounts: data=/data::false
results alive:
results ready:
results limits:
serve runs: serve
serve settings: GRUNTLED_GITHUB_APP_ID GRUNTLED_INFRA_PATHS GRUNTLED_PUBLIC_URL GRUNTLED_REPO HOME
serve values: /tmp
serve security: false true ["ALL"]
serve mounts: data=/data::false github-app=/secrets/app::true scratch=/scratch::false terragrunt=/secrets/terragrunt::true tmp=/tmp::false
serve alive: gruntled health serve
serve ready:
serve limits:
ui runs: ui
ui settings: GRUNTLED_PUBLIC_URL GRUNTLED_UI_ADDRESS
ui values: 127.0.0.1:8080
ui security: false true ["ALL"]
ui mounts: data=/data/results:results:true
ui alive: gruntled health ui
ui ready: gruntled health ui
ui limits: memory'
if ! diff <(echo "$want") <(echo "$got"); then
  echo "FAIL: the example values no longer give what gruntled needs. < is expected, > is what the chart made of them" >&2
  exit 1
fi
