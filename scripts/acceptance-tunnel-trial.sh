#!/bin/sh
# Stands in front of cloudflared in B02 (HUB_CLOUDFLARED_BIN of the tunnel
# service): says which token the supervisor started it with, as a salted hash
# and never the token itself. While the file "real" lies beside it, it then
# hands over to the real cloudflared; without it, it stays running until the
# supervisor ends it, so another line can only mean another start.
set -eu
dir="$(dirname "$0")"
for token_file; do :; done # the last argument of "cloudflared tunnel run"
digest() { if command -v sha256sum >/dev/null 2>&1; then sha256sum; else shasum -a 256; fi; }
hash="$({ cat "$dir/salt" && cat "$token_file"; } | digest)"
if [ -e "$dir/real" ]; then
	echo "trial-tunnel real token-sha256=${hash%% *}"
	exec cloudflared "$@"
fi
echo "trial-tunnel holding token-sha256=${hash%% *}"
exec sleep 2147483647
