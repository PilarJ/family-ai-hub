# Claude Code is pinned by version and checksum (values of the npm registry).
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS cli
RUN set -eu; version=2.1.358; \
    case "$(apk --print-arch)" in \
      aarch64) platform=arm64-musl; sum=sha512-5Pep2fW9+VIUCm02ZZGPMealGtbLFRvCQQFboxEml0q3SxGb4UXFzBtRb5LKW27aqBVRjmW40K/06P6ADmOGdA== ;; \
      x86_64) platform=x64-musl; sum=sha512-4tCEWyxuCRkLzTjMtkGpLcbHZPBKBbZ0Wv/EgXGQEln1CGYOmo1Vv6lJ50dzXUAMryX0qF7YQp/BMDDna7eqxA== ;; \
      *) echo "unsupported architecture" >&2; exit 1 ;; \
    esac; \
    wget -q -O /tmp/cli.tgz "https://registry.npmjs.org/@anthropic-ai/claude-code-linux-$platform/-/claude-code-linux-$platform-$version.tgz"; \
    test "sha512-$(sha512sum /tmp/cli.tgz | cut -d' ' -f1 | xxd -r -p | base64 | tr -d '\n')" = "$sum"; \
    tar -xzf /tmp/cli.tgz -C /tmp; \
    install -m 0755 /tmp/package/claude /claude

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk add --no-cache ca-certificates libgcc libstdc++ ripgrep \
    && adduser -D -H -u 65532 hub \
    && mkdir -m 0700 /private
COPY --from=cli /claude /usr/local/bin/claude
# Built by deploy/ha-apps/package.sh.
COPY --chmod=0755 hubd /usr/local/bin/hubd
# hubd runs as root and starts the CLI as HUB_CLAUDE_RUN_AS. The configuration
# is mounted under /private (0700 root) and /data is closed to 0700 at start.
ENV HUB_OPTIONS_FILE=/data/options.json \
    HUB_CLAUDE_RUN_AS=65532:65532 \
    HUB_WORKER_MODE=ha-bridge \
    HUB_TARGET_DIR=/private/homeassistant \
    HUB_CLAUDE_BIN=/usr/local/bin/claude
ENTRYPOINT ["/usr/local/bin/hubd"]
CMD ["worker"]
