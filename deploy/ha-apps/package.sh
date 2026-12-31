#!/bin/sh
# Assembles a folder that can be copied into the local_apps (/addons) share.
#   deploy/ha-apps/package.sh aarch64|amd64
# HUBD_BINARY=<path> uses a released linux binary instead of building one.
set -eu

case "${1:-}" in
  aarch64) goarch=arm64 ;;
  amd64) goarch=amd64 ;;
  *) echo "Usage: $0 aarch64|amd64" >&2; exit 2 ;;
esac
arch=$1
src=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$src/../.." && pwd)
out="$root/dist/ha-apps/$arch"

rm -rf "$out"
mkdir -p "$out"
if [ -n "${HUBD_BINARY:-}" ]; then
  cp "$HUBD_BINARY" "$out/hubd"
else
  (cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH=$goarch go build -trimpath \
    -ldflags "-s -w -X main.Version=${VERSION:-dev}" -o "$out/hubd" ./cmd/hubd)
fi
cp "$src/repository.yaml" "$out/"
for app in family_hub_bridge family_hub_applier; do
  cp -R "$src/$app" "$out/$app"
  cp "$out/hubd" "$out/$app/hubd"
  # The bundled binary runs on one architecture only.
  other=aarch64
  [ "$arch" = aarch64 ] && other=amd64
  sed "/^  - $other\$/d" "$src/$app/config.yaml" > "$out/$app/config.yaml"
done
rm "$out/hubd"
echo "Done: $out"
echo "Copy the folders family_hub_bridge and family_hub_applier into the shared folder local_apps (formerly addons)."
