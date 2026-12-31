#!/usr/bin/env bash
# Builds dist/family-ai-hub-VERSION.tar.gz. Needs git and Docker with buildx;
# no local Go. The unpacked bundle is used directly: ./hub install --demo
#
#   scripts/build-release.sh VERSION [--arch arm64|amd64] [--allow-dirty]
#
# With HUB_RELEASE_KEY_FILE (a private key from "hubd release keygen", mode 0600)
# it also writes the signed manifest next to the bundle. Optional:
# HUB_RELEASE_NOTES_URL (https), HUB_RELEASE_MIN_FROM (default 1.0.0).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=hub.d/common.sh
. "$ROOT/scripts/hub.d/common.sh"

# Everything signing needs is checked before the long build. The path may be
# relative to where the script was started.
key="${HUB_RELEASE_KEY_FILE:-}"
native=""
if [ -n "$key" ]; then
	case "$key" in /*) ;; *) key="$PWD/$key" ;; esac
	[ -r "$key" ] || die "the key file in HUB_RELEASE_KEY_FILE cannot be read"
	case "$(uname -s)-$(uname -m)" in
	Darwin-arm64) native=darwin-arm64 ;;
	Linux-x86_64) native=linux-amd64 ;;
	Linux-aarch64 | Linux-arm64) native=linux-arm64 ;;
	*) die "only macOS arm64 and Linux amd64 or arm64 can sign a release" ;;
	esac
fi
cd "$ROOT"

version="${1:-}"
[ $# -gt 0 ] && shift
valid_version "$version" || die "usage: scripts/build-release.sh X.Y.Z [--arch arm64|amd64] [--allow-dirty]"
arches="arm64 amd64"
dirty=0
while [ $# -gt 0 ]; do
	case "$1" in
	--arch) arches="${2:?}" && shift ;;
	--allow-dirty) dirty=1 ;;
	*) die "unknown option: $1" ;;
	esac
	shift
done

name="family-ai-hub-$version"
mkdir -p dist
work="$(mktemp -d "$ROOT/dist/.build.XXXXXX")"
trap 'rm -rf "${work:?}"' EXIT
src="$work/src"
stage="$work/$name"
mkdir -p "$src" "$stage/images" "$stage/bin"

# Only committed files (or, for a trial build, tracked and unignored ones)
# enter a release, never local secrets or results.
revision="$(git rev-parse --short=12 HEAD)"
if [ "$dirty" = 1 ]; then
	revision="$revision-dirty"
	git ls-files -z --cached --others --exclude-standard | while IFS= read -r -d '' f; do
		[ -f "$f" ] || continue
		case "$f" in .hub-data/*) continue ;; esac
		mkdir -p "$src/$(dirname "$f")"
		cp -p "$f" "$src/$f"
	done
else
	[ -z "$(git status --porcelain)" ] || die "the working tree is not clean; commit the changes (or --allow-dirty for a trial build)"
	git archive HEAD | tar -x -C "$src"
fi

# Tells apart images of builds that carry the same version (install.sh).
build_id="$(random_hex 16)"
printf '%s\n' "$build_id" >"$stage/BUILD_ID"

build() { docker buildx build --quiet --build-arg "VERSION=$version" "$@" "$src"; }

for arch in $arches; do
	info "Image linux/$arch..."
	build --platform "linux/$arch" --target hub -t "$(image_ref "$stage" "$version")" --label "cz.familyhub.build=$build_id" \
		--output "type=docker,dest=$stage/images/familyhub-$arch.tar" >/dev/null
	gzip -9 "$stage/images/familyhub-$arch.tar"
done
for target in linux/arm64 linux/amd64 darwin/arm64; do
	info "Native hubd and hubtest $target..."
	build --platform "$target" --target binary --output "type=local,dest=$work/bin" >/dev/null
	mv "$work/bin/hubd" "$stage/bin/hubd-${target%/*}-${target#*/}"
	build --platform "$target" --target test-binary --output "type=local,dest=$work/bin" >/dev/null
	mv "$work/bin/hubtest" "$stage/bin/hubtest-${target%/*}-${target#*/}"
done
info "Licences and the list of versions..."
build --target licenses --output "type=local,dest=$work/licenses" >/dev/null
cp "$work/licenses/THIRD_PARTY_LICENSES" "$stage/"

for item in hub scripts compose config docs api examples deploy .env.example README.md CHANGELOG.md LICENSE STATUS.md TEST-REPORT.md REVIEW.md Makefile; do
	[ ! -e "$src/$item" ] || cp -R "$src/$item" "$stage/"
done
# The English ./hub is part of the package and of its checksums.
"$stage/scripts/i18n/build.sh" --strict "$stage" || die "the English version of ./hub is incomplete (scripts/i18n/en.tsv)"
printf '%s\n' "$version" >"$stage/VERSION"
find "$src/internal/db/migrations" -name '*.sql' | wc -l | tr -d ' ' >"$stage/SCHEMA"

if [ -f "$src/deploy/ha-apps/package.sh" ]; then
	for pair in arm64:aarch64 amd64:amd64; do
		info "Home Assistant app ${pair#*:}..."
		HUBD_BINARY="$stage/bin/hubd-linux-${pair%:*}" sh "$src/deploy/ha-apps/package.sh" "${pair#*:}" >/dev/null
	done
	mv "$src/dist/ha-apps" "$stage/ha-apps"
fi

{
	echo "family-ai-hub $version"
	echo "revision $revision"
	echo "built $(date -u +%Y-%m-%dT%H:%M:%SZ)"
	echo "image-architectures $arches"
	sed -n 's/^FROM \(--[^ ]* \)\{0,1\}\([^ ]*@sha256:[0-9a-f]*\).*/base-image \2/p' "$src/Dockerfile"
	sed -n 's/^ *image: \([^$ ]*@sha256:[0-9a-f]*\)/runtime-image \1/p' "$src/compose/compose.yaml" | sort -u
	sed 's/^/go-module /' "$work/licenses/MODULES"
} >"$stage/VERSIONS"

(cd "$stage" && find . -type f ! -name SHA256SUMS | sed 's#^\./##' | LC_ALL=C sort | while IFS= read -r f; do
	sha_sum "$f"
done >SHA256SUMS)

# COPYFILE_DISABLE keeps macOS metadata files out of the archive.
COPYFILE_DISABLE=1 tar -czf "dist/$name.tar.gz" -C "$work" "$name"
if [ -n "$key" ]; then
	# Signed by the hubd of this very build; the key never enters Docker.
	"$stage/bin/hubd-$native" release sign --bundle "dist/$name.tar.gz" --key "$key" \
		--keys "$src/config/release-keys.txt" \
		--min-from "${HUB_RELEASE_MIN_FROM:-}" --notes-url "${HUB_RELEASE_NOTES_URL:-}" >/dev/null ||
		die "the package is built but not signed"
	info "Signature: dist/$name.manifest.json and dist/$name.manifest.json.sig"
fi
info "Done: dist/$name.tar.gz"
