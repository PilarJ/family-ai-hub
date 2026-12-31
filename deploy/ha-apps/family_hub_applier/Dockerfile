FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS certs
RUN apk add --no-cache ca-certificates

# No shell and no other program: the image holds the binary and the root certificates.
FROM scratch
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
# Built by deploy/ha-apps/package.sh.
COPY --chmod=0755 hubd /usr/local/bin/hubd
# SUPERVISOR_TOKEN is provided by the Supervisor (homeassistant_api: true).
ENV HUB_OPTIONS_FILE=/data/options.json \
    HUB_VERIFIER=ha \
    HUB_HA_URL=http://supervisor/core \
    HUB_TARGET_DIR=/homeassistant \
    HUB_BACKUP_DIR=/data/backups
ENTRYPOINT ["/usr/local/bin/hubd"]
CMD ["applier"]
