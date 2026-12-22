# syntax=docker/dockerfile:1
# ---- Stage 1: build the retraction-checker CLI from upstream source ----
# The CLI used to be cross-compiled on a workstation by vendor-cli.sh and
# committed as bin/retraction-checker-pp-cli-linux (Git LFS). Nothing in the
# image said which upstream source that binary came from.
#
# Now the image builds it from one pinned upstream commit, stamped on the
# image as the label org.pubvera.cli.commit. Same pattern as pubvera-recallis.
#
# PP_LIBRARY_COMMIT is declared before the first FROM so it is global. An ARG
# declared after a FROM exists only in that stage; each stage that needs the
# value re-declares it with a bare ARG and inherits this default. Declaring
# the default inside the builder stage only left the label empty on
# pubvera-recallis (measured 2026-09-24), and CI now fails on that.
# 0d3fe99 (2026-11-10) is the first reviewed pin that keeps an expression of
# concern apart from a retraction (separate expression_of_concern and concern_*
# fields, both can be set) and only counts Crossref updated-by as evidence.
# It also exits 1 on a failed lookup; main.go maps that to a fixed message.
ARG PP_LIBRARY_COMMIT=0d3fe99f4474f3396f5f7bdb85efda50295ed409

FROM golang:1.26-alpine AS cli-builder
ARG PP_LIBRARY_COMMIT
RUN CGO_ENABLED=0 go install -trimpath \
    github.com/mvanhorn/printing-press-library/library/other/retraction-checker/cmd/retraction-checker-pp-cli@${PP_LIBRARY_COMMIT}

# ---- Stage 2: build the Go web server ----
FROM golang:1.26-alpine AS web-builder
WORKDIR /build
# The CalVer version from the release workflow; "dev" for any other build.
ARG APP_VERSION=dev
COPY go.mod go.sum ./
RUN go mod download
COPY main.go semaphore.go csp.go csp_report.go mcp.go index.html ./
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-X main.version=${APP_VERSION}" -o /out/server .
COPY index.html /out/

# ---- Stage 3: minimal runtime ----
# Pinned to a minor release, not :latest. :latest moves on its own, so a
# rebuild with no code change could ship a different base system. 3.24 is the
# same line grantvera, recallis and bibliovera run.
# The stage has a name because CI rebuilds it on every run (no-cache-filters:
# runtime in .github/workflows/deploy.yml). A cached apk layer keeps the package
# versions of the build that wrote the cache: on 2026-12-22 it still held
# busybox 1.37.0-r32 while the fixes were in 1.37.0-r33 to r35.
FROM alpine:3.24 AS runtime
# The unprivileged user the server runs as (see USER below). UID 10001 is the
# same as pubvera-bibliovera and pubvera-grantvera. adduser -D also creates
# /home/app, which is where the CLI keeps its small HTTP cache.
# zlib CVE-2026-4738 is fixed in 1.4-r0; the OpenSSL CVEs (libcrypto3, libssl3)
# are fixed in 3.5.9-r1. Upgrade those packages by name so the base image's
# vulnerable builds are replaced. busybox, busybox-binsh and ssl_client follow
# busybox CVE-2026-140044 (fixed in 1.37.0-r32), measured with grype 0.122.1
# on 2026-12-02 for pubvera-bibliovera; still never a bare apk upgrade.
RUN apk add --no-cache ca-certificates wget && apk upgrade --no-cache zlib libcrypto3 libssl3 busybox busybox-binsh ssl_client && adduser -D -u 10001 app
WORKDIR /app
COPY --from=web-builder /out/server ./server
COPY --from=web-builder /out/index.html ./index.html
COPY --from=cli-builder /go/bin/retraction-checker-pp-cli ./retraction-checker
RUN chmod +x ./server ./retraction-checker

# The upstream commit the CLI was built from, readable with docker inspect.
ARG PP_LIBRARY_COMMIT
LABEL org.pubvera.cli.commit=${PP_LIBRARY_COMMIT}

# The CalVer version the server reports on /version.
ARG APP_VERSION=dev
LABEL org.opencontainers.image.version=$APP_VERSION

ENV CLI_BIN=/app/retraction-checker
# PORT is set in the image so it does not depend on docker-compose.yml. Until
# 2026-09-23 main.go defaulted to 8092 (devicera's port) and only the compose
# file's PORT=8093 hid it.
ENV PORT=8093
EXPOSE 8093
# The probe reads PORT, the same variable main.go listens on, so the two
# cannot disagree.
HEALTHCHECK --interval=30s --timeout=10s --start-period=5s --retries=3 \
  CMD wget -qO- "http://localhost:${PORT:-8093}/healthz" || exit 1
# The server ran as root (UID 0, measured with docker top on 2026-10-10). The
# container has no mounts; the only writes are the CLI's HTTP cache under the
# home directory, which this user owns. CI checks the UID of PID 1 in the
# running image.
USER app
CMD ["./server"]
