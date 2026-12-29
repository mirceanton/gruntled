FROM ghcr.io/opentofu/opentofu:1.13.14-minimal@sha256:4a7279de70791ed245ae136f5434632a18b34443549557d806fde49124806368 AS tofu

FROM --platform=$BUILDPLATFORM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS terragrunt
ARG TARGETARCH
# renovate: datasource=github-releases depName=gruntwork-io/terragrunt extractVersion=^v(?<version>.+)$
ARG TERRAGRUNT_VERSION=1.2.4
WORKDIR /download
RUN url="https://github.com/gruntwork-io/terragrunt/releases/download/v${TERRAGRUNT_VERSION}" \
  && wget -q "$url/terragrunt_linux_${TARGETARCH}" "$url/SHA256SUMS" \
  && grep " terragrunt_linux_${TARGETARCH}\$" SHA256SUMS | sha256sum -c - \
  && install "terragrunt_linux_${TARGETARCH}" /usr/local/bin/terragrunt

FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ENV CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum main.go version.go ./
COPY internal ./internal
ARG GRUNTLED_VERSION=dev
RUN go build -trimpath -ldflags "-X main.version=${GRUNTLED_VERSION}" -o /out/gruntled .

# A release replaces this stage with the binaries that GoReleaser built, which are in the same places. See .goreleaser.yaml.
FROM scratch AS binary
ARG TARGETPLATFORM
COPY --from=build /out/gruntled /$TARGETPLATFORM/gruntled

FROM build AS build-level1
COPY test/level1 ./test/level1
RUN go test -c -tags level1 -o /out/level1.test ./test/level1

FROM build AS build-level2
COPY test/level1 ./test/level1
RUN go test -c -tags level1,level2 -o /out/level2.test ./test/level1

FROM build AS build-level3
COPY test/github ./test/github
COPY test/level1 ./test/level1
RUN go test -c -tags level1,level2,level3 -o /out/level3.test ./test/level1

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS gruntled
ARG TARGETPLATFORM
# Alpine removes old packages from its repository, so git is pinned to a minor version.
# Some providers, such as 1Password's, are built for glibc. gcompat lets them run here.
RUN apk add --no-cache gcompat 'git=~2.56'
COPY --from=tofu /usr/local/bin/tofu /usr/local/bin/tofu
COPY --from=terragrunt /usr/local/bin/terragrunt /usr/local/bin/terragrunt
COPY --from=binary /$TARGETPLATFORM/gruntled /usr/local/bin/gruntled
# Only a container's own network can reach the UI and the metrics at these addresses, until someone publishes the ports.
ENV GRUNTLED_RESULTS_DIR=/data/results GRUNTLED_SCRATCH_DIR=/scratch GRUNTLED_UI_ADDRESS=:8080 GRUNTLED_METRICS_ADDRESS=:8081
WORKDIR /repo
ENTRYPOINT ["gruntled"]

# The image above, plus the level 1 tests and what test/scenario.sh needs.
FROM gruntled AS level1
RUN apk add --no-cache bash jq
COPY test /test
COPY --from=build-level1 /out/level1.test /usr/local/bin/level1.test
WORKDIR /test/level1
ENTRYPOINT ["level1.test"]

# The same tests with state in S3, plus the level 2 ones.
FROM level1 AS level2
RUN apk add --no-cache curl
COPY --from=build-level2 /out/level2.test /usr/local/bin/level2.test
ENTRYPOINT ["level2.test"]

# The level 3 tests, with git's HTTP server for the fake GitHub.
FROM level2 AS level3
RUN apk add --no-cache 'git-daemon=~2.56'
COPY --from=build-level3 /out/level3.test /usr/local/bin/level3.test
ENTRYPOINT ["level3.test"]

# The default target.
FROM gruntled
