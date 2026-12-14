# foldbase — a single static binary, no CGO (modernc.org/sqlite).
#
# Build context is this directory: the Go module is the whole image, so nothing
# else in the repo needs to reach the daemon. See .dockerignore beside this file.
#
# The runtime is distroless/static, not alpine or debian-slim: with CGO off the
# binary needs no libc at all, so a base that ships one — plus a shell and a
# package manager — would only add size and attack surface.

# Base images are pinned by digest; Dependabot (docker, /go) keeps tag and digest current.
# golang:1.26.12-alpine on 2026-12-11.
FROM --platform=$BUILDPLATFORM golang:1.26.12-alpine@sha256:e48d0fb2a2d1aa6959b08cc4424ac6ec0f166af3812b6beec13b56dfc401c674 AS build
WORKDIR /src
ENV GOWORK=off CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Cross-compile from the builder's own architecture rather than emulating the
# target. A pure-Go build needs nothing from the target platform, so a multi-arch
# `buildx` run costs one native compile per arch instead of a QEMU one.
ARG TARGETOS TARGETARCH
RUN GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -ldflags="-s -w" -o /foldbase .

# :nonroot runs as uid 65532 — the plain tag is root, and nothing here needs it.
# gcr.io/distroless/static-debian12:nonroot on 2026-12-11.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
LABEL org.opencontainers.image.source="https://github.com/dotlabshq/foldbase" \
      org.opencontainers.image.description="foldbase server (Go, static binary)"
COPY --from=build /foldbase /foldbase
ENV PORT=3001
# The realm's auth-service, by name (workspace ADR 0014; Flect RFC-0023). With FOLDBASE_AUTH
# asking for tokens and an issuer known (FOLDBASE_JWT_ISSUER, else APP_PUBLIC_URL), the key
# set is read from it; FOLDBASE_JWKS_URI still wins, and an empty value means none.
ENV AUTH_SERVICE_URL=http://auth:3000
EXPOSE 3001
ENTRYPOINT ["/foldbase"]
