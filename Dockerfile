# syntax=docker/dockerfile:1.28

FROM node:24.24.0-slim AS frontend
WORKDIR /build/app
# Corepack resolves pnpm from the packageManager field of app/package.json.
ENV COREPACK_ENABLE_DOWNLOAD_PROMPT=0
RUN corepack enable
COPY app/package.json app/pnpm-lock.yaml app/pnpm-workspace.yaml app/.npmrc ./
COPY app/scripts/install-deps.mjs ./scripts/install-deps.mjs
COPY app/third_party ./third_party
RUN pnpm install --frozen-lockfile
COPY VERSION /build/VERSION
COPY app/ .
ENV PUBLIC_KOMBIFY_EDITION=selfhost-oss
RUN pnpm build

FROM golang:1.27.5-alpine AS backend
WORKDIR /build
ENV GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
COPY --from=frontend /build/app/build-static ./internal/frontend/dist
ARG HOMELAB_PRODUCT_VERSION=""
ARG GIT_COMMIT=""
RUN set -eu; \
    version="${HOMELAB_PRODUCT_VERSION:-$(tr -d '[:space:]' < VERSION)}"; \
    printf '%s' "$version" | grep -Eq '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; \
    revision="${GIT_COMMIT:-dev}"; \
    if [ "$revision" != dev ]; then printf '%s' "$revision" | grep -Eq '^[0-9a-f]{40}$'; fi; \
    CGO_ENABLED=0 GOOS=linux go build -buildvcs=false -trimpath \
      -tags homelab_static_ui \
      -ldflags="-s -w -X main.version=${version} -X main.buildRevision=${revision}" \
      -o /out/homelab ./cmd/homelab; \
    CGO_ENABLED=0 go build -mod=readonly -buildvcs=false -trimpath \
      -o /out/guard-release-tool ./cmd/guard-release-tool

# Pre-sign source CI stops at backend. Only the numeric product release builds
# this complete runtime, after Guard has been published from that public main SHA.
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS signed-runtime
RUN apk add --no-cache bash ca-certificates curl jq tar
WORKDIR /build
COPY VERSION ./VERSION
COPY --from=backend /out/guard-release-tool /usr/local/bin/guard-release-tool
COPY scripts/new-linux-stackkit-spec-templates.sh ./scripts/new-linux-stackkit-spec-templates.sh
COPY docs/examples/seeds ./docs/examples/seeds
COPY scripts/stackkits-release-env.sh ./scripts/
COPY scripts/os-compat/depot-matrix.json ./scripts/os-compat/
ARG GIT_COMMIT=""
ARG HOMELAB_PRODUCT_VERSION=""
RUN set -eu; \
    . ./scripts/stackkits-release-env.sh; load_stackkits_release scripts/os-compat/depot-matrix.json; \
    version="${HOMELAB_PRODUCT_VERSION:-$(tr -d '[:space:]' < VERSION)}"; \
    test "$version" = "$(tr -d '[:space:]' < VERSION)"; \
    printf '%s' "$GIT_COMMIT" | grep -Eq '^[0-9a-f]{40}$'; \
    base="https://github.com/kombifyio/Homelab/releases/download/guard-v${version}"; \
    mkdir -p /app/guard-release; \
    for asset in release-manifest.json release-manifest.sigstore.json \
      homelab-linux-amd64 homelab-linux-amd64.sigstore.json \
      homelab-linux-arm64 homelab-linux-arm64.sigstore.json \
      stackkit-runtime-linux-amd64.tar.gz stackkit-runtime-linux-arm64.tar.gz; do \
      curl --fail --silent --show-error --location "${base}/${asset}" --output "/app/guard-release/${asset}"; \
    done; \
    guard-release-tool verify /app/guard-release --expected-source "$GIT_COMMIT" --require-runtime-bundles; \
    jq -e --arg version "$version" --arg tag "$STACKKIT_RELEASE_TAG" --arg archive "$STACKKIT_RELEASE_ARCHIVE_SHA256" \
      '.version == $version and .stackkits.version == $tag and .stackkits.archiveSha256 == $archive and .stackkits.candidate == null' \
      /app/guard-release/release-manifest.json >/dev/null; \
    tar --extract --gzip --file /app/guard-release/stackkit-runtime-linux-amd64.tar.gz --directory /app; \
    jq -e --slurpfile manifest /app/guard-release/release-manifest.json --arg kit "$STACKKIT_RELEASE_KIT" \
      --arg index "$STACKKIT_RELEASE_INDEX_SHA256" --arg binary "$(sha256sum /app/.stackkit/bin/stackkit | cut -d' ' -f1)" \
      '$manifest[0].stackkits as $runtime | .schemaVersion == "homelab.stackkit-release-pin/v2" and .kit == $kit and \
       .platform.os == "linux" and .platform.arch == "amd64" and .version == $runtime.version and .indexSha256 == $index and \
       .archiveSha256 == $runtime.archiveSha256 and .binarySha256 == $runtime.binarySha256 and .binarySha256 == $binary' \
      /app/.stackkit/stackkits-release-pin.json >/dev/null; \
    echo "$STACKKIT_RELEASE_COMPATIBILITY_SHA256  /app/.stackkit/stackkits-compatibility-v1.json" | sha256sum -c -; \
    echo "$STACKKIT_RELEASE_USE_CASE_CATALOG_SHA256  /app/.stackkit/stackkits-use-case-catalog-v1.json" | sha256sum -c -; \
    for record in /app/.stackkit/stackkits-compatibility-v1.json /app/.stackkit/stackkits-use-case-catalog-v1.json; do \
      jq -e --arg tag "$STACKKIT_RELEASE_TAG" --arg source "$STACKKIT_RELEASE_SOURCE_COMMIT" --arg public "$STACKKIT_RELEASE_PUBLIC_COMMIT" \
        '.release | .tag == $tag and .version == $tag[1:] and .sourceSha == $source and .publicSourceSha == $public' "$record" >/dev/null; \
    done

# Catalog and authoring templates belong to the controller. They never modify
# the immutable signed archive/tree served to a Guard.
RUN set -eu; \
    . ./scripts/stackkits-release-env.sh; load_stackkits_release scripts/os-compat/depot-matrix.json; \
    base="https://github.com/${STACKKIT_RELEASE_REPO}/releases/download/${STACKKIT_RELEASE_TAG}"; \
    curl --fail --silent --show-error --location "${base}/stackkits-release-index-v1.json" --output /tmp/index.json; \
    echo "${STACKKIT_RELEASE_INDEX_SHA256}  /tmp/index.json" | sha256sum -c -; \
    mkdir -p /app/stackkits; \
    for kit in basement-kit cloud-kit modern-homelab; do \
      entry="$(jq -er --arg kit "$kit" --arg version "$STACKKIT_RELEASE_TAG" --arg repo "$STACKKIT_RELEASE_REPO" \
        'select(.schemaVersion == "stackkits-release-index/v1" and .release.version == $version and (.release.repository | ascii_downcase) == ($repo | ascii_downcase)) | \
         [.assets[] | select(.kit == $kit and .platform.os == "linux" and .platform.arch == "amd64")] | \
         if length == 1 and .[0].version == $version and .[0].channel == "stable" and .[0].archive.name == ("stackkits-" + $kit + "_" + $version[1:] + "_linux_amd64.tar.gz") \
         then .[0].archive.name + " " + .[0].archive.sha256 else error("invalid StackKits release index entry") end' /tmp/index.json)"; \
      set -- $entry; \
      if [ "$kit" = "$STACKKIT_RELEASE_BOOTSTRAP_KIT" ]; then \
        test "$1" = "$STACKKIT_RELEASE_ARCHIVE"; test "$2" = "$STACKKIT_RELEASE_ARCHIVE_SHA256"; \
      fi; \
      curl --fail --silent --show-error --location "${base}/$1" --output /tmp/catalog.tar.gz; \
      echo "$2  /tmp/catalog.tar.gz" | sha256sum -c -; \
      tar --extract --gzip --file /tmp/catalog.tar.gz --directory /app/stackkits \
        --exclude=stackkit --exclude=stackkit-server --exclude=stackkit-mcp --exclude=stackkit-content-bridge \
        --exclude=tofu --exclude=terramate --exclude=providers; \
      test -s "/app/stackkits/$kit/stackkit.yaml"; \
    done; \
    bash scripts/new-linux-stackkit-spec-templates.sh; \
    cp -R dist/spec-templates /app/stackkits/spec-templates; \
    # The generator writes them for its own user only; Homelab runs as 10001.
    chmod -R a+rX /app/stackkits/spec-templates

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
ARG GIT_COMMIT=""
ARG HOMELAB_PRODUCT_VERSION=""
LABEL org.opencontainers.image.revision="${GIT_COMMIT}" \
      org.opencontainers.image.version="${HOMELAB_PRODUCT_VERSION}" \
      org.opencontainers.image.source="https://github.com/kombifyio/Homelab"
RUN apk add --no-cache ca-certificates curl docker-cli docker-cli-compose git jq openssh-client su-exec
RUN addgroup -S -g 10001 homelab && adduser -S -D -u 10001 -G homelab homelab && mkdir -p /data && chown homelab:homelab /data
COPY --from=backend /out/homelab /app/homelab
COPY --chmod=755 scripts/selfhost-entrypoint.sh /app/selfhost-entrypoint.sh
COPY install.sh /app/install.sh
COPY install.ps1 /app/install.ps1
COPY --from=signed-runtime /app/.stackkit /app/.stackkit
COPY --from=signed-runtime /app/stackkits /app/stackkits
COPY --from=signed-runtime /app/guard-release /app/guard-release
ENV KOMBIFY_EDITION=selfhost-oss
ENV HOMELAB_AUTH_MODE=local
ENV HOMELAB_DATA_DIR=/data
ENV HOMELAB_STACKKITS_DIR=/app/stackkits
ENV HOMELAB_STACKKIT_CLI=/app/.stackkit/bin/stackkit
ENV HOMELAB_STACKKIT_ARTIFACTS_MODE=cli
ENV HOMELAB_STACKKIT_RELEASE_CACHE=/app/.stackkit/releases
ENV HOMELAB_STACKKIT_RELEASE_PIN=/app/.stackkit/stackkits-release-pin.json
ENV HOMELAB_STACKKIT_COMPATIBILITY_MANIFEST=/app/.stackkit/stackkits-compatibility-v1.json
ENV HOMELAB_STACKKIT_USE_CASE_CATALOG=/app/.stackkit/stackkits-use-case-catalog-v1.json
ENV HOMELAB_STACKKIT_SPEC_TEMPLATES=/app/stackkits/spec-templates
ENV HOMELAB_STACKKIT_RELEASE_BUNDLE=/app/guard-release/stackkit-runtime-linux-amd64.tar.gz
ENV HOMELAB_GUARD_RELEASE_DIR=/app/guard-release
ENV HOMELAB_GUARD_RELEASE_SOURCE=kombifyio/Homelab
ENV PORT=5260
ENV HOMELAB_PORT=5260
EXPOSE 5260 5263
WORKDIR /app
VOLUME ["/data"]
# The entrypoint repairs persistent ownership, then execs Homelab as 10001:10001.
USER root
ENTRYPOINT ["/app/selfhost-entrypoint.sh"]
