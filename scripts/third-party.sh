#!/bin/sh
# Collects the licences of every Go module linked into hubd and into the
# cloudflared binary of the runtime image, from the module cache (or the module
# proxy). Needs the Go toolchain; the Dockerfile runs it inside the builder.
#   CLOUDFLARED_BIN=path scripts/third-party.sh LICENSES_FILE [MODULES_FILE]
set -eu
cd "$(dirname "$0")/.."

out=${1:?usage: third-party.sh LICENSES_FILE [MODULES_FILE]}
list=${2:-/dev/null}
cf=${CLOUDFLARED_BIN:?CLOUDFLARED_BIN must point to the shipped cloudflared binary}

# licences MODULE VERSION DIR prints every licence file of a module.
licences() {
	printf '\n== %s %s\n' "$1" "$2"
	found=
	for f in "$3"/*; do
		case $(printf '%s' "${f##*/}" | tr '[:upper:]' '[:lower:]') in
		license* | licence* | copying* | notice*) ;;
		*) continue ;;
		esac
		[ -f "$f" ] || continue
		printf '\n-- %s\n\n' "${f##*/}"
		cat "$f"
		found=1
	done
	[ -n "$found" ] || {
		echo "no licence file found for $1" >&2
		exit 1
	}
}

# Union over the shipped targets: some modules are platform specific.
modules=$(for target in linux/amd64 linux/arm64 darwin/arm64; do
	GOOS=${target%/*} GOARCH=${target#*/} go list -deps \
		-f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/hubd
done | LC_ALL=C sort -u)

printf '%s\n' "$modules" | awk '{print $1, $2}' >"$list"

empty=$(mktemp -d) # downloads run outside this module
{
	echo "Third-party software linked into hubd"
	printf '\n== Go standard library and runtime (%s)\n\n' "$(go env GOVERSION)"
	cat "$(go env GOROOT)/LICENSE"
	printf '%s\n' "$modules" | while read -r path version dir; do
		licences "$path" "$version" "$dir"
	done
	# cloudflared is copied into the runtime image as the upstream binary. Its
	# licence is the plain Apache License 2.0, the text go-oidc carries too.
	printf '\n== cloudflared (https://github.com/cloudflare/cloudflared), Apache-2.0, Copyright Cloudflare, Inc.\n'
	printf 'Unmodified upstream binary in the runtime image.\n\n'
	cat "$(go list -m -f '{{.Dir}}' github.com/coreos/go-oidc/v3)/LICENSE"
	printf '\n== Go modules compiled into cloudflared, built with %s (standard library licence above)\n' \
		"$(go version "$cf" | sed 's/.*: //')"
	# A replaced module is the one that was compiled in.
	cf_modules=$(go version -m "$cf" | awk '
		$1 == "dep" { if (path != "") print path, version; path = $2; version = $3 }
		$1 == "=>" { path = $2; version = $3 }
		END { if (path != "") print path, version }')
	[ -n "$cf_modules" ] || {
		echo "no module list in $cf" >&2
		exit 1
	}
	printf '%s\n' "$cf_modules" | while read -r path version; do
		dir=$(cd "$empty" && go mod download -json "$path@$version" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",*$/\1/p')
		licences "$path" "$version" "$dir"
	done
	cat <<'NOTE'

== Container images

The runtime image is based on Alpine Linux and contains its packages
(including the PostgreSQL client tools), each under its own licence; see
/lib/apk/db/installed inside the image. PostgreSQL (PostgreSQL License) is
used as an unmodified upstream image and is not redistributed in this bundle.
NOTE
} >"$out"
rmdir "$empty"
