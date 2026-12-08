# checkov:skip=CKV_DOCKER_4:Remote official artifacts use ADD --checksum for mandatory SHA256 verification.
# Runtime files come from Alpine certificates/metadata and static Go clients.
# No libc package, shell or package manager enters the final scratch image.
# From-source equivalent of Dockerfile.release.

# Stage 1: Build the binary from source.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:0b07b382df676c9676f48b3a675e0bf1b7fdd9b99d359351f2358fe9244d6eeb AS builder
RUN apk add --no-cache git
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod set -eu; \
    CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} GOARM=7 \
    go build -trimpath -ldflags="-s -w" -o /portwing ./cmd/portwing

# Compose v5.8.1 with explicit containerd, compression, x/net and OpenTelemetry pins, isolated from Portwing modules.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:0b07b382df676c9676f48b3a675e0bf1b7fdd9b99d359351f2358fe9244d6eeb AS compose-builder
ADD --checksum=sha256:186a0cd4ba95a5a9b98f4768d86d3ea29b9e8d96ec09df0eec50f4bf6be8deaf https://github.com/docker/compose/archive/60046ef6022f64924562cb01806aaee0353ea5a1.tar.gz /tmp/compose.tar.gz
ARG TARGETARCH
WORKDIR /compose
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod set -eu; \
    tar -xzf /tmp/compose.tar.gz --strip-components=1 \
    && go get github.com/containerd/containerd/v2@v2.4.2 \
        golang.org/x/net@v0.63.0 github.com/klauspost/compress@v1.20.5 \
        go.opentelemetry.io/otel@v1.47.0 go.opentelemetry.io/otel/sdk@v1.47.0 \
        go.opentelemetry.io/otel/trace@v1.47.0 \
    && go mod tidy \
    && go mod verify \
    && CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} GOARM=7 go build -trimpath -tags e2e \
        -ldflags="-w -X github.com/docker/compose/v5/internal.Version=v5.8.1-portwing.1" \
        -o /docker-compose ./cmd

FROM scratch AS docker-amd64
ADD --checksum=sha256:061642059fa7f2ed9b2f04a327a951cff4249585cf04b2661c2a6539197c9962 https://download.docker.com/linux/static/stable/x86_64/docker-29.10.1.tgz /tmp/docker.tgz

FROM scratch AS docker-arm64
ADD --checksum=sha256:a38c8a9ef6d17bce07499bfd3a3688542274769dc3b4f75c06ea2705fe65053e https://download.docker.com/linux/static/stable/aarch64/docker-29.10.1.tgz /tmp/docker.tgz

FROM scratch AS docker-arm
ADD --checksum=sha256:64e904668b30def335d933d5318b6310927a90a68570073d81741af78e71b1fd https://download.docker.com/linux/static/stable/armhf/docker-29.10.1.tgz /tmp/docker.tgz

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS rootfs
ARG TARGETARCH
RUN ALPINE_BRANCH="v$(cut -d. -f1,2 /etc/alpine-release)" \
    && apk add --no-cache --initdb --root /out \
        --repository "https://dl-cdn.alpinelinux.org/alpine/${ALPINE_BRANCH}/main" \
        --repository "https://dl-cdn.alpinelinux.org/alpine/${ALPINE_BRANCH}/community" \
        --keys-dir /etc/apk/keys \
        ca-certificates-bundle alpine-release \
    && mkdir -p /out/etc /out/usr/bin \
    && echo 'portwing:x:65532:65532:portwing:/home/portwing:/sbin/nologin' >>/out/etc/passwd \
    && echo 'portwing:x:65532:' >>/out/etc/group \
    && install -d -o 65532 -g 65532 /out/home/portwing /out/data/stacks \
    && install -d -m 0700 -o 65532 -g 65532 /out/data/credentials \
    && rm -rf /out/var/cache/apk/*

# Only static Docker and Compose clients enter the runtime.
# Every arch stage is a checksum-pinned ADD; the matching tarball is picked
# below so no FROM line has to resolve a build argument.
COPY --from=docker-amd64 /tmp/docker.tgz /tmp/docker-amd64.tgz
COPY --from=docker-arm64 /tmp/docker.tgz /tmp/docker-arm64.tgz
COPY --from=docker-arm /tmp/docker.tgz /tmp/docker-arm.tgz
COPY --from=compose-builder /docker-compose /out/usr/bin/docker-compose
COPY --from=compose-builder /compose/LICENSE /out/usr/share/licenses/docker-compose/LICENSE
RUN tar -xzf "/tmp/docker-${TARGETARCH}.tgz" -C /out/usr/bin --strip-components=1 docker/docker \
    && chmod 755 /out/usr/bin/docker /out/usr/bin/docker-compose \
    && mkdir -p /out/usr/libexec/docker/cli-plugins \
    && ln -s ../../../bin/docker-compose /out/usr/libexec/docker/cli-plugins/docker-compose \
    && rm /tmp/docker-amd64.tgz /tmp/docker-arm64.tgz /tmp/docker-arm.tgz

# Final image: static clients plus the source-built binary. Runs as the dedicated
# `portwing` user (UID 65532); reaching the host Docker socket requires adding
# the socket's group at deploy time via group_add / --group-add (see examples/
# and SECURITY.md).
FROM scratch
COPY --from=rootfs /out /
COPY --from=builder /portwing /usr/bin/portwing

# DOCKER_CONFIG points at the /tmp tmpfs so `docker login` during compose
# deploys can write config.json under a read-only root filesystem.
ENV HOME=/home/portwing \
    DOCKER_CONFIG=/tmp/.docker

USER 65532:65532

# /data/stacks is pre-created owned by 65532 in the rootfs stages, so volumes
# initialized from it are writable by the non-root user.
VOLUME /data/stacks
EXPOSE 3000

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["/usr/bin/portwing", "healthcheck"]

ENTRYPOINT ["/usr/bin/portwing"]