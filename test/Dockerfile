# Tools for checking the throwaway project without gruntled.
FROM ghcr.io/opentofu/opentofu:1.13.2-minimal@sha256:622dc6bb98b105c18f53cf419ab64a4f3b88bd9f8c16cc978cf89e4202f4613f AS tofu

FROM alpine:3.25.1
ARG TARGETARCH
# renovate: datasource=github-releases depName=gruntwork-io/terragrunt extractVersion=^v(?<version>.+)$
ARG TERRAGRUNT_VERSION=1.2.0
RUN apk add --no-cache bash curl git jq
RUN cd /tmp \
  && url="https://github.com/gruntwork-io/terragrunt/releases/download/v${TERRAGRUNT_VERSION}" \
  && curl -fsSLO "$url/terragrunt_linux_${TARGETARCH}" \
  && curl -fsSL "$url/SHA256SUMS" | grep " terragrunt_linux_${TARGETARCH}\$" | sha256sum -c - \
  && install "terragrunt_linux_${TARGETARCH}" /usr/local/bin/terragrunt \
  && rm "terragrunt_linux_${TARGETARCH}"
COPY --from=tofu /usr/local/bin/tofu /usr/local/bin/tofu
