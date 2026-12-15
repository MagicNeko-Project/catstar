FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27-alpine AS builder-catstar-backup

WORKDIR /src/app/catstar-backup
COPY app/catstar-backup/go.mod app/catstar-backup/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY app/catstar-backup/ ./
ARG TARGETOS TARGETARCH TARGETVARIANT
ARG VERSION COMMIT BUILD_DATE
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 \
    GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH} \
    GOARM=${TARGETVARIANT#v} \
    go build -ldflags="-s -w -X main.version=${VERSION} -X main.gitCommit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
    -o /out/catstar-backup ./cmd/catstar-backup

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27-alpine AS builder-rcrypt

WORKDIR /src/app/rcrypt
COPY app/rcrypt/go.mod app/rcrypt/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY app/rcrypt/ ./
ARG TARGETOS TARGETARCH TARGETVARIANT
ARG VERSION COMMIT BUILD_DATE
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 \
    GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH} \
    GOARM=${TARGETVARIANT#v} \
    go build -ldflags="-s -w -X main.version=${VERSION} -X main.gitCommit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
    -o /out/rcrypt ./cmd/rcrypt

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27-alpine AS builder-segproxy

WORKDIR /src/app/segproxy
COPY app/segproxy/go.mod app/segproxy/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY app/segproxy/ ./
ARG TARGETOS TARGETARCH TARGETVARIANT
ARG VERSION COMMIT BUILD_DATE
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 \
    GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH} \
    GOARM=${TARGETVARIANT#v} \
    go build -ldflags="-s -w -X main.version=${VERSION} -X main.gitCommit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
    -o /out/segproxy ./cmd/segproxy

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27-alpine AS builder-netheal

WORKDIR /src/app/netheal
COPY app/netheal/go.mod app/netheal/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY app/netheal/ ./
ARG TARGETOS TARGETARCH TARGETVARIANT
ARG VERSION COMMIT BUILD_DATE
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 \
    GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH} \
    GOARM=${TARGETVARIANT#v} \
    go build -ldflags="-s -w -X main.version=${VERSION} -X main.gitCommit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
    -o /out/netheal ./cmd/netheal

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27-alpine AS builder-syncd

WORKDIR /src/app/syncd
COPY app/syncd/go.mod app/syncd/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY app/syncd/ ./
ARG TARGETOS TARGETARCH TARGETVARIANT
ARG VERSION COMMIT BUILD_DATE
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 \
    GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH} \
    GOARM=${TARGETVARIANT#v} \
    go build -ldflags="-s -w -X main.version=${VERSION} -X main.gitCommit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
    -o /out/syncd ./cmd/syncd

FROM gcr.io/distroless/static-debian13:latest AS distroless
COPY --from=builder-catstar-backup /out/catstar-backup /usr/local/bin/catstar-backup
COPY --from=builder-rcrypt /out/rcrypt /usr/local/bin/rcrypt
COPY --from=builder-segproxy /out/segproxy /usr/local/bin/segproxy
COPY --from=builder-netheal /out/netheal /usr/local/bin/netheal
COPY --from=builder-syncd /out/syncd /usr/local/bin/syncd

FROM docker.io/library/debian:trixie-slim AS debian-base
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates openssh-client bash \
    && rm -rf /var/lib/apt/lists/*

FROM debian-base AS debian-slim
COPY --from=builder-catstar-backup /out/catstar-backup /usr/local/bin/catstar-backup
COPY --from=builder-rcrypt /out/rcrypt /usr/local/bin/rcrypt
COPY --from=builder-segproxy /out/segproxy /usr/local/bin/segproxy
COPY --from=builder-netheal /out/netheal /usr/local/bin/netheal
COPY --from=builder-syncd /out/syncd /usr/local/bin/syncd
WORKDIR /app
COPY . /app

FROM debian-base AS debian
RUN apt-get update && apt-get install -y --no-install-recommends \
    curl gnupg zsh git python3 python3-pip ansible \
    && rm -rf /var/lib/apt/lists/*
RUN curl -fsSL https://pkg.cloudflare.com/cloudflare-main.gpg -o /usr/share/keyrings/cloudflare-main.gpg \
    && echo 'deb [signed-by=/usr/share/keyrings/cloudflare-main.gpg] https://pkg.cloudflare.com/cloudflared any main' > /etc/apt/sources.list.d/cloudflared.list \
    && apt-get update && apt-get install -y --no-install-recommends cloudflared \
    && rm -rf /var/lib/apt/lists/*
COPY --from=builder-catstar-backup /out/catstar-backup /usr/local/bin/catstar-backup
COPY --from=builder-rcrypt /out/rcrypt /usr/local/bin/rcrypt
COPY --from=builder-segproxy /out/segproxy /usr/local/bin/segproxy
COPY --from=builder-netheal /out/netheal /usr/local/bin/netheal
COPY --from=builder-syncd /out/syncd /usr/local/bin/syncd
WORKDIR /app
COPY . /app

FROM docker.io/library/alpine:latest AS alpine-base
RUN apk add --no-cache ca-certificates openssh-client bash

FROM alpine-base AS alpine-slim
COPY --from=builder-catstar-backup /out/catstar-backup /usr/local/bin/catstar-backup
COPY --from=builder-rcrypt /out/rcrypt /usr/local/bin/rcrypt
COPY --from=builder-segproxy /out/segproxy /usr/local/bin/segproxy
COPY --from=builder-netheal /out/netheal /usr/local/bin/netheal
COPY --from=builder-syncd /out/syncd /usr/local/bin/syncd
WORKDIR /app
COPY . /app

FROM alpine-base AS alpine
RUN apk add --no-cache zsh git python3 py3-pip ansible
RUN apk add --no-cache cloudflared --repository=https://dl-cdn.alpinelinux.org/alpine/edge/testing
COPY --from=builder-catstar-backup /out/catstar-backup /usr/local/bin/catstar-backup
COPY --from=builder-rcrypt /out/rcrypt /usr/local/bin/rcrypt
COPY --from=builder-segproxy /out/segproxy /usr/local/bin/segproxy
COPY --from=builder-netheal /out/netheal /usr/local/bin/netheal
COPY --from=builder-syncd /out/syncd /usr/local/bin/syncd
WORKDIR /app
COPY . /app
