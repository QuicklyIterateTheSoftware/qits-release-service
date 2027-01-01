# Shared go-service Dockerfile (qits-3026): one static Go binary on UBI minimal.
#
# Built by qits-release-service (or qits-bootstrap-gocli during cold start) from the repository
# root, with optional build args populated from .config/qits/release.yml:
#   QITS_RUNTIME_PACKAGES — space-separated RPM packages installed via microdnf
#   QITS_RUNTIME_DIRS     — space-separated <abs-path>:<octal-mode> dirs owned by 1001:root
#   QITS_VERSION_VAR      — Go -ldflags -X symbol stamped with QITS_VERSION
#   QITS_VERSION          — release version stamped into QITS_VERSION_VAR (default: dev)

ARG QITS_DOMAIN=wohlben.eu

# --- build: the static binary -----------------------------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/hub/library/golang:1.27 AS build
ARG QITS_DOMAIN
ARG GOPROXY
ARG GONOSUMDB
ARG QITS_VERSION_VAR=""
ARG QITS_VERSION=dev
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=secret,id=qits-client-id \
    --mount=type=secret,id=qits-client-secret \
    set -eu; \
    GOPROXY="${GOPROXY:-https://registry.qits.$QITS_DOMAIN/artifacts/go/go,https://registry.qits.$QITS_DOMAIN/artifacts/go/golang,off}"; \
    GONOSUMDB="${GONOSUMDB:-qits.$QITS_DOMAIN}"; \
    export GOPROXY GONOSUMDB; \
    id="$(cat /run/secrets/qits-client-id 2>/dev/null || true)"; \
    secret="$(cat /run/secrets/qits-client-secret 2>/dev/null || true)"; \
    if [ -n "$secret" ]; then \
      NETRC=/tmp/qits-netrc; export NETRC; \
      (umask 077; printf 'machine registry.qits.%s login %s password %s\n' \
        "$QITS_DOMAIN" "$id" "$secret" > "$NETRC"); \
    fi; \
    status=0; \
    go mod download || status=$?; \
    rm -f /tmp/qits-netrc; \
    [ "$status" = 0 ] || exit "$status"; \
    GOPROXY=off go build -trimpath -ldflags "-s -w${QITS_VERSION_VAR:+ -X ${QITS_VERSION_VAR}=${QITS_VERSION:-dev}}" -o /out/service .

# --- runtime ------------------------------------------------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/redhat/ubi9/ubi-minimal:9.6
ARG QITS_RUNTIME_PACKAGES=""
ARG QITS_RUNTIME_DIRS=""
WORKDIR /work

RUN set -euf; \
    if [ -n "$QITS_RUNTIME_PACKAGES" ]; then \
      microdnf install -y --nodocs --setopt=install_weak_deps=0 $QITS_RUNTIME_PACKAGES; \
      microdnf clean all; \
    fi; \
    curl --version >/dev/null; \
    for spec in $QITS_RUNTIME_DIRS; do \
      dir="${spec%:*}"; \
      mode="${spec##*:}"; \
      [ -n "$dir" ] && [ -n "$mode" ] && [ "$dir" != "$spec" ]; \
      mkdir -p "$dir"; \
      chown 1001:root "$dir"; \
      chmod "$mode" "$dir"; \
    done

COPY --from=build --chown=1001:root /out/service /work/service

ENV HOME=/tmp
EXPOSE 8080 443
USER 1001
ENTRYPOINT ["/work/service"]
