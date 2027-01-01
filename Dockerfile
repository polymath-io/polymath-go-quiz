# syntax=docker/dockerfile:1

# Build stage. CGO_ENABLED=0 produces a statically linked binary — no libc,
# libpthread or anything else at runtime — which is what lets the final stage
# be a shell-less image. The server embeds its questions and web assets with
# go:embed, so cmd/ and internal/ are all the source it needs; the api/ tree
# (TypeSpec toolchain) is never part of a Go build here.
FROM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build

WORKDIR /build

# Module files first, so a source-only change does not re-download dependencies.
COPY go.mod go.sum ./
RUN go mod download

# COPY of a directory copies its contents, not the directory itself, so each
# source needs its own destination or go build and go:embed cannot find them.
COPY cmd/ ./cmd/
COPY internal/ ./internal/

# -trimpath keeps machine paths out of the binary; -s -w drops symbol tables
# and DWARF. Panic traces survive anyway: Go's runtime symbolizes through
# pclntab, which the linker always emits and neither flag removes (verified:
# a build with these exact flags still panics naming main.main and file:line).
# Only rich debug info — variable types, locals — is gone.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /quiz-server ./cmd/quiz-server

# Final stage: gcr.io/distroless/static-debian13 has no shell, no package
# manager and no C library — fine, because the binary is static. Debian 13
# matches SUPPORT_POLICY.md, which still lists only Debian 13 (older
# -debian12 tags are deprecated and no longer updated), and it matches the
# Debian trixie base of golang:1.27.5. Both images are pinned by digest so a
# rebuild pulls exactly what this commit saw; bump deliberately, like pinning
# GitHub Actions to a SHA in CI.
FROM gcr.io/distroless/static-debian13@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

# 65532 is the uid distroless nonroot images use. The server writes nothing and
# listens on 8083, above the privileged port range, so root buys it nothing.
USER 65532:65532

COPY --from=build /quiz-server /quiz-server

EXPOSE 8083

# Exec form (a JSON array), not a shell string: quiz-server becomes PID 1 and
# receives SIGTERM/SIGINT straight from the container runtime, which is how
# `docker stop` and Ctrl-C reach it. A shell-wrapped entrypoint would leave
# signals stuck in /bin/sh — and this image has no /bin/sh at all.
ENTRYPOINT ["/quiz-server"]

# No HEALTHCHECK: distroless has no shell or curl to write one with, and the
# app already answers /healthz and /readyz on its main port for orchestrators
# (Kubernetes probes, a future Compose healthcheck) to poll.
