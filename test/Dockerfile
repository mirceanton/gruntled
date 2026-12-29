# Tools for checking the throwaway project without gruntled.
FROM ghcr.io/opentofu/opentofu:1.13.14-minimal@sha256:4a7279de70791ed245ae136f5434632a18b34443549557d806fde49124806368 AS tofu

FROM alpine:3.25.1
ARG TARGETARCH
# renovate: datasource=github-releases depName=gruntwork-io/terragrunt extractVersion=^v(?<version>.+)$
ARG TERRAGRUNT_VERSION=1.2.4
RUN apk add --no-cache bash curl git jq
RUN cd /tmp \
  && url="https://github.com/gruntwork-io/terragrunt/releases/download/v${TERRAGRUNT_VERSION}" \
  && curl -fsSLO "$url/terragrunt_linux_${TARGETARCH}" \
  && curl -fsSL "$url/SHA256SUMS" | grep " terragrunt_linux_${TARGETARCH}\$" | sha256sum -c - \
  && install "terragrunt_linux_${TARGETARCH}" /usr/local/bin/terragrunt \
  && rm "terragrunt_linux_${TARGETARCH}"
COPY --from=tofu /usr/local/bin/tofu /usr/local/bin/tofu
