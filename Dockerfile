# Build environment and base images are pinned by digest.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X main.Version=$VERSION" -o /out/hubd ./cmd/hubd

# Only built for --target tools, so a tree without cmd/hubtest still builds the hub.
FROM build AS build-tools
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w" -o /out/hubtest ./cmd/hubtest

FROM scratch AS test-binary
COPY --from=build-tools /out/hubtest /hubtest

# Release artefacts, extracted with --output by scripts/build-release.sh.
FROM scratch AS binary
COPY --from=build /out/hubd /hubd

# The tunnel service runs cloudflared from this image under `hubd tunnel`.
FROM cloudflare/cloudflared:2026.12.2@sha256:1984c699f48667554b8249e4f4953bf3d217ec20a9f6974a3770fb79712087e4 AS cloudflared

FROM build AS build-licenses
COPY scripts/third-party.sh scripts/third-party.sh
# Its modules are listed in the notices too.
COPY --from=cloudflared /usr/local/bin/cloudflared /tmp/cloudflared
RUN mkdir /licenses && CLOUDFLARED_BIN=/tmp/cloudflared sh scripts/third-party.sh /licenses/THIRD_PARTY_LICENSES /licenses/MODULES

FROM scratch AS licenses
COPY --from=build-licenses /licenses/ /

# One runtime image for services and for backup/restore (needs pg_dump).
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS base
RUN apk add --no-cache ca-certificates tzdata postgresql18-client \
    && adduser -D -H -u 10001 hub \
    && mkdir -m 1777 /tunnel-status /public-status /panel-tls /panel-cert
# These four: a named volume takes this mode on first use; only one service (the
# tunnel, the public one, the panel gate) mounts it writable, and it runs as the
# installing user.
COPY --from=cloudflared /usr/local/bin/cloudflared /usr/local/bin/cloudflared
COPY --from=build /out/hubd /usr/local/bin/hubd
USER 10001:10001
ENTRYPOINT ["hubd"]

FROM base AS tools
COPY --from=build-tools /out/hubtest /usr/local/bin/hubtest

FROM base AS hub
