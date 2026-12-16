# Self-contained, multi-architecture build. This is the image published to
# ghcr.io/mrt-coder/songkey for every release.
#
# Nothing is compiled on the server that runs it: the release workflow builds
# this image once per architecture and publishes it. To build it yourself:
#   docker build -t songkey .
#
# The base images are the official ones, read through Google's mirror of Docker
# Hub, whose limit on anonymous pulls breaks builds on shared machines.

# The compiler runs on the build machine's own architecture and cross-compiles,
# which is much faster than emulating the target.
FROM --platform=$BUILDPLATFORM mirror.gcr.io/library/golang:1.22-alpine AS build

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev

WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -ldflags="-s -w -X main.version=${VERSION}" -o /out/songkey ./cmd/server

# Debian rather than Alpine because the standalone yt-dlp build is linked
# against glibc and will not run on musl.
FROM mirror.gcr.io/library/debian:bookworm-slim

ARG TARGETARCH

# yt-dlp is deliberately "latest" at build time: YouTube changes break older
# builds within weeks. A newer release picks up a newer yt-dlp.
RUN set -eux; \
    case "$TARGETARCH" in \
        amd64) asset=yt-dlp_linux ;; \
        arm64) asset=yt-dlp_linux_aarch64 ;; \
        *) echo "unsupported architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl; \
    curl -fsSL -o /usr/local/bin/yt-dlp \
        "https://github.com/yt-dlp/yt-dlp/releases/latest/download/$asset"; \
    chmod +x /usr/local/bin/yt-dlp; \
    apt-get purge -y curl; \
    apt-get autoremove -y; \
    rm -rf /var/lib/apt/lists/*

COPY --from=build /out/songkey /usr/local/bin/songkey

VOLUME ["/data"]
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/songkey"]
