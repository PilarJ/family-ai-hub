#!/usr/bin/env bash
# Tests of publish-check.sh and publish-prepare.sh. Needs git, no Docker.
# Run: bash scripts/publish-check-test.sh
#
# Every "private" value below is made up and put together at run time, so this
# file passes the check it tests.
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work:?}"' EXIT
failed=0

check() { # name expected actual
	[ "$2" = "$3" ] && return 0
	printf 'FAIL %s: expected "%s", got "%s"\n' "$1" "$2" "$3" >&2
	printf '%s\n' "${out:-}" | sed 's/^/  | /' >&2
	failed=1
}

# No personal git configuration (signing, hooks, templates) takes part.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
noreply="1+tester@users.noreply.github.com"
export GIT_AUTHOR_NAME=Tester GIT_AUTHOR_EMAIL="$noreply"
export GIT_COMMITTER_NAME=Tester GIT_COMMITTER_EMAIL="$noreply"

at="@"
private="someone${at}mailhost-private.net"
homemac="/Us""ers/someone/project/x"
homelinux="/ho""me/someone/.config/y"
hometmp="/priv""ate/tmp/someone-501/session/z"
body="MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj"
pem="$(printf -- '-----BEGIN %s KEY-----\n%s\n-----END %s KEY-----' PRIVATE "$body" PRIVATE)"
filler="Q7wErTyUiOpAsDfGhJkLzXcVbNm1234567890QwErTy"
github="gh""p_$filler"
anthropic="sk-""ant-api03-$filler"
age="AGE-SECRET-""KEY-1QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN"
hubtoken="hub""p_$filler"
aws="AKI""AQ7WERTYUIOPASDFG"
jwt="eyJ""hbGciOiJIUzI1NiJ9.eyJ""zdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N"
denied="mcp.secret-family-domain.cz"

# program DIR: what the wrapper needs, in a made-up repository.
program() {
	mkdir -p "$1/scripts" "$1/cmd"
	cp "$ROOT"/scripts/publish-check.sh "$ROOT"/scripts/publish-prepare.sh "$1/scripts/"
	cp -R "$ROOT/cmd/publishcheck" "$1/cmd/"
	cp "$ROOT/go.mod" "$ROOT/go.sum" "$1/"
}

# scan DIR [ARGS...]: sets $out and $status.
scan() {
	out="$(bash "$ROOT/scripts/publish-check.sh" "$@" 2>&1)"
	status=$?
}
repo() { # NAME: a clean repository with one commit
	d="$work/$1"
	git init -q "$d"
	echo hello >"$d/README"
	commit "$d" "chore: start"
}
commit() { git -C "$1" add -A -f && git -C "$1" commit -q --allow-empty -m "$2"; }
# found NAME KIND VALUE: the last scan failed, named the kind and not the value.
found() {
	check "$1 status" 1 "$status"
	case "$out" in *"$2"*) ;; *) check "$1 kind" "$2" "$out" ;; esac
	case "$out" in *"$3"*) check "$1 hides the value" hidden printed ;; esac
}

printf '%s\nword:Zuzka\nŽofie\n' "$denied" >"$work/deny"
export HUB_PUBLISH_DENY="$work/deny"
# Most cases must behave the same with and without gitleaks on this computer.
export HUB_PUBLISH_GITLEAKS="$work/no-gitleaks"

# What must pass: placeholders, fixtures and paths that only look like a home.
repo clean
cat >"$d/notes" <<NOTES
user${at}example.com x${at}hub.test $noreply noreply${at}anthropic.com
https://u:pw${at}db.example.net/x
/Us""ers/<name>/x internal/ho""me/refresh.go
github.com/x/y v1.2.3 image${at}sha256:00
Zuzkanka
NOTES
commit "$d" "docs: placeholders"
scan --deny "$work/deny" "$d"
check "clean repository" 0 "$status"

# Each kind, once in a file, once only in history (removed by a later commit)
# and once in a plain directory without git.
i=0
while IFS='|' read -r kind value; do
	i=$((i + 1))
	repo "file$i"
	printf 'x %s y\n' "$value" >"$d/leak.txt"
	scan --deny "$work/deny" "$d"
	found "$kind in an uncommitted file" "$kind" "$value"
	commit "$d" "chore: add"
	rm "$d/leak.txt"
	commit "$d" "chore: remove"
	scan --deny "$work/deny" "$d"
	found "$kind in history" "$kind" "$value"
	case "$out" in *"history "*leak.txt*) ;; *) check "$kind history label" "history … leak.txt" "$out" ;; esac
	mkdir -p "$work/plain$i/sub"
	printf '%s\n' "$value" >"$work/plain$i/sub/.hidden"
	scan --deny "$work/deny" "$work/plain$i"
	found "$kind in a directory" "$kind" "$value"
done <<KINDS
email|$private
home-path|$homemac
home-path|$homelinux
home-path|$hometmp
token|$github
token|$anthropic
token|$age
token|$hubtoken
token|$aws
token|$jwt
deny-list|$denied
deny-list|Zuzka
KINDS

# Keys span lines.
repo key
printf '%s\n' "$pem" >"$d/id"
scan --deny "$work/deny" "$d"
found "private key block" private-key "$body"
printf '{"k": "-----BEGIN %s KEY-----\\n%s\\n"}\n' PRIVATE "$body" >"$d/id"
scan --deny "$work/deny" "$d"
found "private key in one line" private-key "$body"

repo message
commit "$d" "fix: asked by $private"
scan "$d"
found "commit message" email "$private"

repo tagged
git -C "$d" tag -a v1 -m "see $denied"
scan --deny "$work/deny" "$d"
found "tag message" deny-list "$denied"

repo filename
echo x >"$d/$denied.txt"
commit "$d" "chore: add"
scan --deny "$work/deny" "$d"
found "file name" deny-list "$denied"

for field in AUTHOR COMMITTER; do
	repo "id$field"
	(export "GIT_${field}_EMAIL=person${at}users-mail.net" && commit "$d" "chore: as someone")
	scan "$d"
	found "$field e-mail" identity "person${at}users-mail.net"
	scan --allow-email "person${at}users-mail.net" "$d"
	check "$field e-mail allowed by hand" 0 "$status"
done

# An address in example.com is fine in a file but is no identity to publish.
repo idexample
(export GIT_AUTHOR_EMAIL="x${at}example.com" && commit "$d" "chore: as example")
scan "$d"
found "example identity" identity "x${at}example.com"

scan --deny "$work/nothing" "$work/clean"
check "missing deny list given by hand" 2 "$status"
cp "$work/deny" "$work/clean/deny"
commit "$work/clean" "chore: deny list by mistake"
scan --deny "$work/clean/deny" "$work/clean"
check "tracked deny list" 2 "$status"
scan "$work/nowhere"
check "no such directory" 2 "$status"
git clone -q --depth 1 "file://$work/file1" "$work/shallow"
scan "$work/shallow"
check "shallow history" 2 "$status"

# ---- 1. the deny list is not optional ----
last() { printf '%s\n' "$out" | tail -n 1; }
says_unchecked() { case "$(last)" in *"NOT checked"*) check "$1" ok ok ;; *) check "$1" "last line says NOT checked" "$(last)" ;; esac; }
repo fresh
main="$work/main"
git init -q "$main"
mkdir -p "$main/scripts"
program "$main"
commit "$main" "chore: start"
git -C "$main" worktree add -q "$work/tree" -b other
bare_scan() { # SCRIPTS_ROOT ARGS...: without the list from the environment
	local r="$1"
	shift
	out="$(unset HUB_PUBLISH_DENY && bash "$r/scripts/publish-check.sh" "$@" 2>&1)"
	status=$?
}
bare_scan "$main" "$work/fresh"
check "missing deny list" 2 "$status"
bare_scan "$main" --no-deny "$work/fresh"
check "no-deny" 0 "$status"
says_unchecked "no-deny, clean"
bare_scan "$main" --no-deny "$work/file1"
check "no-deny with findings" 1 "$status"
says_unchecked "no-deny, findings"
printf '# only a comment\n\n' >"$main/.publish-deny"
bare_scan "$main" "$work/fresh"
check "empty deny list" 2 "$status"
printf '%s\n' "$denied" >"$main/.publish-deny"
bare_scan "$work/tree" "$work/fresh"
check "deny list of the main checkout" 0 "$status"
repo wt
echo "$denied" >"$d/x"
commit "$d" "chore: add"
bare_scan "$work/tree" "$d"
found "deny list of the main checkout used" deny-list "$denied"
rm "$main/.publish-deny"
mkdir "$work/plaindeny"
cp "$work/deny" "$work/plaindeny/list"
scan --deny "$work/plaindeny/list" "$work/plaindeny"
check "deny list inside a plain directory" 2 "$status"

# ---- 2. names in history ----
repo diacritics
echo same >"$d/a.txt"
echo same >"$d/Žofie-poznámky.txt" # same content, so no blob carries this name
commit "$d" "chore: add"
rm "$d/Žofie-poznámky.txt"
commit "$d" "chore: remove"
scan "$d"
found "deleted file name with diacritics" deny-list "Žofie"

repo merge
git -C "$d" checkout -q -b side
echo side >"$d/side"
commit "$d" "chore: side"
git -C "$d" checkout -q -
echo main >"$d/main"
commit "$d" "chore: main"
git -C "$d" merge -q --no-ff --no-commit side
cp "$d/README" "$d/Žofie.txt" # added by the merge itself
commit "$d" "chore: merge"
rm "$d/Žofie.txt"
commit "$d" "chore: remove"
scan "$d"
found "name added by a merge" deny-list "Žofie"

repo hidden
printf 'x %s\n' "$github" >"$d/$denied.txt"
commit "$d" "chore: add"
scan "$d"
found "finding in a file with a denied name" token "$denied"

# ---- 3. token formats ----
e="" # splits the made-up tokens below, so this file passes the check
i=0
while IFS= read -r value; do
	i=$((i + 1))
	mkdir "$work/token$i"
	printf 'x = "%s"\n' "$value" >"$work/token$i/f"
	scan "$work/token$i"
	found "token format $i" token "$value"
done <<TOKENS
s${e}k-proj-Ab_c-$filler
s${e}k-svcacct-A-b_$filler
s${e}k-admin-_x-$filler
s${e}k-Ab_$filler
s${e}k-ant-oat01-_-$filler
gh${e}o_$filler
gh${e}s_1234_$filler.$filler
gh${e}r_$filler
github${e}_pat_11ABCDEFG0_$filler$filler
xox${e}b-1234567890-1234567890-$filler
xapp${e}-1-A0123-4567-$filler
https://hooks.slack.com/serv${e}ices/T0AB12CD3/B0AB12CD3/$filler
ASI${e}AQ7WERTYUIOPASDFG
aws_secret${e}_access_key = wJal${e}rXUtnFEMI/K7MD${e}ENG+bPxRfiCYzQ9rT4vU2k
GOC${e}SPX-Ab_c-$filler
ya2${e}9.a0Ab_c-$filler
eyJ${e}hIjoiMTIz$filler$filler
eyJ${e}0eXAiOiJKV1QifQ$filler$filler$filler
eyJ${e}hbGciOiJIUzI1NiJ9.eyJ${e}pc3MiOiJhYmMifQ.Zm9vYmFyYmF6cXV4
AGE-SECRET-${e}KEY-PQ-1QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN
hub${e}a_Ab-_$filler
hub${e}sec_Ab-_$filler
hub${e}app_Ab-_$filler
TOKENS

# ---- 4. credentials and addresses in URLs ----
i=0
while IFS='|' read -r kind value; do
	i=$((i + 1))
	mkdir "$work/url$i"
	printf 'x %s y\n' "$value" >"$work/url$i/f"
	scan "$work/url$i"
	found "url case $i" "$kind" "${value#*://}"
done <<URLS
url-password|postgres://admin:Zk9vTq2mRw${at}db.private-host.net/x
url-password|https://jan:Zk9vTq2mRw${at}192.168.7.7/x
url-password|redis://:Zk9vTq2mRw${at}cache:6379
email|https://x.net?$private
email|https://x.net#$private
email|https://a.net,$private
email|(https://a.net)[$private]
email|https://$private
URLS
mkdir "$work/urlok"
cat >"$work/urlok/f" <<URLOK
postgres://u:Zk9vTq2${at}db.example.net https://a:Zk9vTq2${at}hub.test https://a:Zk9vTq2${at}example.cz
postgres://hub:\${PW}${at}postgres:5432 https://a:\$PW${at}h https://u:<password>${at}h https://u:****${at}h
redis://u:{{ password }}${at}cache
github.com/example/module v1.2.3 h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWG3hSuFU=
URLOK
scan "$work/urlok"
check "placeholder credentials" 0 "$status"
if command -v gitleaks >/dev/null; then
	HUB_PUBLISH_GITLEAKS=gitleaks scan "$work/urlok"
	check "placeholders and go.sum lines pass gitleaks" 0 "$status"
fi

# ---- whatever cannot be checked fails ----
mkdir "$work/binary"
printf 'a\0b\n' >"$work/binary/f"
scan "$work/binary"
found "binary file" binary "a.b"
repo binhist
printf 'a\0b\n' >"$d/f"
commit "$d" "chore: add"
rm "$d/f"
commit "$d" "chore: remove"
scan "$d"
found "binary file in history" binary "a.b"

repo unreadable
echo x >"$d/f"
chmod 000 "$d/f"
scan "$d"
check "unreadable file" 2 "$status"
chmod 644 "$d/f"
mkdir -p "$work/unreaddir/sub"
chmod 000 "$work/unreaddir/sub"
scan "$work/unreaddir"
check "unreadable directory" 2 "$status"
chmod 755 "$work/unreaddir/sub"

repo broken
blob="$(git -C "$d" rev-parse HEAD:README)"
rm -f "$d/.git/objects/${blob:0:2}/${blob:2}"
scan "$d"
check "git error" 2 "$status"

mkdir -p "$work/nested/inner"
git init -q "$work/nested/inner"
scan "$work/nested"
check "nested repository" 2 "$status"
mkdir "$work/fresh/sub"
scan "$work/fresh/sub"
check "inside a repository but not its top" 2 "$status"
rmdir "$work/fresh/sub"
git clone -q --bare "$work/file1" "$work/bare"
scan "$work/bare"
check "bare repository" 2 "$status"
repo submodule
git -C "$d" update-index --add --cacheinfo "160000,$(git -C "$d" rev-parse HEAD),mod"
git -C "$d" commit -q -m "chore: submodule"
git -C "$d" rm -q --cached mod
git -C "$d" commit -q -m "chore: remove"
scan "$d"
check "submodule in history" 2 "$status"

mkdir "$work/link"
ln -s "$homemac" "$work/link/l"
scan "$work/link"
found "symlink target" home-path "$homemac"

repo notes
git -C "$d" notes add -m "$private"
scan "$d"
found "git note" email "$private"
repo tagger
(export GIT_COMMITTER_EMAIL="$private" && git -C "$d" tag -a v1 -m release)
scan "$d"
found "tagger e-mail" identity "$private"

printf 'Žofie\0' >"$work/utf16"
scan --deny "$work/utf16" "$work/fresh"
check "deny list that is not text" 2 "$status"

# ---- gitleaks ----
scan "$work/fresh"
check "clean before gitleaks" 0 "$status"
case "$out" in *"gitleaks"*) ;; *) check "says gitleaks is missing" "gitleaks mentioned" "$out" ;; esac
cat >"$work/leaky" <<'STUB'
#!/bin/sh
while [ $# -gt 0 ]; do [ "$1" = --report-path ] && report="$2"; [ "$1" = dir ] && dir="$2"; shift; done
printf '[\n {\n  "RuleID": "stub-rule",\n  "StartLine": 1,\n  "Secret": "SHOULD-NOT-APPEAR",\n  "File": "%s/1"\n }\n]\n' "$dir" >"$report"
exit 3
STUB
printf '#!/bin/sh\nexit 1\n' >"$work/crashing"
chmod +x "$work/leaky" "$work/crashing"
HUB_PUBLISH_GITLEAKS="$work/leaky" scan "$work/fresh"
found "gitleaks finding" "gitleaks:stub-rule" SHOULD-NOT-APPEAR
HUB_PUBLISH_GITLEAKS="$work/crashing" scan "$work/fresh"
check "gitleaks failure" 2 "$status"
if command -v gitleaks >/dev/null; then
	HUB_PUBLISH_GITLEAKS=gitleaks scan "$work/fresh"
	check "real gitleaks, clean" 0 "$status"
	HUB_PUBLISH_GITLEAKS=gitleaks scan "$work/token6"
	case "$out" in *gitleaks:*) ;; *) check "real gitleaks finds" "gitleaks: finding" "$out" ;; esac
else
	echo "publish-check-test: gitleaks is not installed, its real run was not tried"
fi

# ---- exemptions are whole documentation forms or listed one by one ----
i=0
while IFS= read -r value; do
	i=$((i + 1))
	mkdir "$work/bypass$i"
	printf 'x %s y\n' "$value" >"$work/bypass$i/f"
	scan "$work/bypass$i"
	found "password bypass $i" url-password "${value#*://}"
done <<BYPASS
https://jan:Zk9v${at}a.test${at}db.private-host.net
postgres://admin:Zk9vTq2mRw${at}db.lan/x
postgres://admin:Zk9vTq2mRw${at}nas.local
postgres://admin:Zk9vTq2mRw${at}localhost:5432
postgres://admin:Zk9vTq2mRw${at}127.0.0.1
https://jan:\$Zk9vTq2-mRw${at}db.private-host.net
https://jan:%Zk9vTq2mRw${at}db.private-host.net
https://jan:<Zk9vTq2mRw${at}db.private-host.net
https://jan:{Zk9vTq2mRw${at}db.private-host.net
https://jan:[Zk9vTq2mRw${at}db.private-host.net
https://jan:*Zk9vTq2mRw${at}db.private-host.net
https://jan:\\Zk9vTq2mRw${at}db.private-host.net
https://jan:\${PW}Zk9vTq2mRw${at}db.private-host.net
https://jan:ab${at}db.private-host.net
BYPASS

# A documentation host at the end of a list exempts nothing before it.
i=0
while IFS= read -r value; do
	i=$((i + 1))
	mkdir "$work/span$i"
	printf 'x %s y\n' "$value" >"$work/span$i/f"
	scan "$work/span$i"
	found "documentation host after a list $i" url-password "${value#*://}"
done <<SPANS
https://user:real${at}private-host.net,x${at}example.com
https://user:Zk9vTq2mRw,x${at}example.com
https://user:Zk9vTq2mRw;x${at}example.com
https://user:Zk9vTq2mRw|x${at}example.com
https://user:x${at}a.test${at}db.example.net
SPANS
# An address is left to the URL finding only when it is its password and host.
hits() { printf '%s\n' "$out" | grep -c "^  $1  "; }
scan "$work/span1"
check "address inside the password is reported too" 1 "$(hits email)"
mkdir "$work/inpassword" "$work/exact" "$work/beside"
printf 'https://u:%s;Zk9vTq2mRw%sdb.private-host.net\n' "$private" "$at" >"$work/inpassword/f"
scan "$work/inpassword"
found "address in a reported URL" email "$private"
# The tail of the password before the host is not the whole password, so it counts.
check "address in a reported URL, count" 2 "$(hits email)"
printf 'postgres://admin:Zk9vTq2mRw%sdb.private-host.net/x\n' "$at" >"$work/exact/f"
scan "$work/exact"
check "password and host are one finding" "1 0" "$(hits url-password) $(hits email)"
printf 'https://u:pw%sdb.example.net,%s https://u:pw%shub.test;%s\n' "$at" "$private" "$at" "$private" >"$work/beside/f"
scan "$work/beside"
found "address beside an exempted URL" email "$private"

# A private key is accepted only as the whole block it was listed with.
key_block() { printf -- '-----BEGIN %s KEY-----\n%s\n%s\n-----END %s KEY-----\n' PRIVATE "$body" "$1" PRIVATE; }
# listed DIR: an allow list made from the hashes the last scan printed.
listed() { printf '%s\n' "$out" | sed -n 's/^  private-key  \([^:]*\):[0-9]*  sha256:\(.*\)$/\1	private-key	\2	made up/p'; }
mkdir "$work/keys"
key_block AAAAfirstkey >"$work/keys/id"
scan "$work/keys"
listed >"$work/keyallow"
scan --allow "$work/keyallow" "$work/keys"
check "listed key" 0 "$status"
key_block BBBBotherkey >"$work/keys/id"
scan --allow "$work/keyallow" "$work/keys"
found "another key with the same first line" private-key "$body"
{
	key_block AAAAfirstkey
	key_block BBBBotherkey
} >"$work/keys/id"
scan --allow "$work/keyallow" "$work/keys"
found "a second key in a listed file" private-key "$body"
i=0
for broken in \
	'-----BEGIN %s KEY-----\n' \
	'x = "-----BEGIN %s KEY-----"\n-----END %s KEY-----\n' \
	"-----BEGIN %s KEY-----\\n$body\\n" \
	"-----BEGIN %s KEY-----\\n-----BEGIN %s KEY-----\\n$body\\n-----END %s KEY-----\\n"; do
	i=$((i + 1))
	mkdir "$work/nokey$i"
	# shellcheck disable=SC2059 # the format is the fixture
	printf -- "$broken" PRIVATE PRIVATE PRIVATE >"$work/nokey$i/id"
	scan "$work/nokey$i"
	found "header without a readable body $i" private-key "$body"
	case "$(printf '%s\n' "$out" | grep "id:1\$")" in
	*private-key*) ;;
	*) check "header without a body $i cannot be listed" "a finding without a hash" "$out" ;;
	esac
done

# Both sides of the deny list are compared as NFKC, case folded.
caron="$(printf '\314\214')" # combining caron: Z + caron is not the byte string of Ž
repo nfd
git -C "$d" config core.precomposeunicode false
echo "x Z${caron}ofie y" >"$d/f"
commit "$d" "chore: add"
scan "$d"
found "decomposed text in a file" deny-list "ofie"
case "$out" in *f:1*) ;; *) check "decomposed text, the file" f:1 "$out" ;; esac
git -C "$d" mv f "Z${caron}ofie.txt"
echo clean >"$d/Z${caron}ofie.txt"
commit "$d" "chore: rename"
scan "$d"
case "$out" in *"(name hidden)"* | *"<name hidden>"*) check "decomposed file name" ok ok ;; *) check "decomposed file name" "a hidden name" "$out" ;; esac
repo nfdmessage
git -C "$d" config core.precomposeunicode false
commit "$d" "fix: asked by Z${caron}ofie"
scan "$d"
found "decomposed text in a commit message" deny-list "ofie"
printf 'Z%sofie\nstraße\n' "$caron" >"$work/denynfd"
mkdir "$work/nfc" "$work/fold"
echo "ŽOFIE" >"$work/nfc/f"
scan --deny "$work/denynfd" "$work/nfc"
found "decomposed entry in the deny list" deny-list "OFIE"
echo "STRASSE" >"$work/fold/f"
scan --deny "$work/denynfd" "$work/fold"
found "case folding" deny-list "STRASSE"

# --no-deny excludes no file, not even the deny list.
repo nodeny
printf '%s\n' "$private" >"$d/.publish-deny"
scan --no-deny "$d"
found "deny list file with --no-deny" email "$private"

sha() { printf '%s' "$1" | { sha256sum 2>/dev/null || shasum -a 256; } | cut -d' ' -f1; }
entry() { printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$(sha "$3")" "made up in the test"; }
repo allow
mkdir "$d/a" "$d/b"
echo "$private" >"$d/a/f"
commit "$d" "chore: add"
entry a/f email "$private" >"$work/allow.tsv"
scan --allow "$work/allow.tsv" "$d"
check "listed value" 0 "$status"
case "$out" in *"$private"*) check "allow hides the value" hidden printed ;; esac
scan "$d"
found "without the list" email "$private"
case "$out" in *"sha256:$(sha "$private")"*) ;; *) check "prints the hash to list" hash "$out" ;; esac
echo "$private" >"$d/b/f"
scan --allow "$work/allow.tsv" "$d"
found "listed value in another file" email "$private"
case "$out" in *b/f*) ;; *) check "names the other file" b/f "$out" ;; esac
rm "$d/b/f"
echo "x$private" >"$d/a/f"
scan --allow "$work/allow.tsv" "$d"
found "changed value at a listed place" email "x$private"
git -C "$d" checkout -q a/f
# The entry holds in history too, but only for its path.
git -C "$d" mv a/f b/f
commit "$d" "chore: move"
scan --allow "$work/allow.tsv" "$d"
found "listed value moved" email "$private"
entry b/f email "$private" >>"$work/allow.tsv"
scan --allow "$work/allow.tsv" "$d"
check "both paths listed" 0 "$status"
{
	entry a/f email "$private"
	entry b/f email "$private"
	entry a/f token "never there"
} >"$work/unused"
scan --allow "$work/unused" "$d"
check "unused entry" 0 "$status"
case "$out" in *"unused allow entry"*":3"*) ;; *) check "unused entry is reported" "unused allow entry … :3" "$out" ;; esac
case "$out" in *":1 "* | *":2 "*) check "used entries are not reported" no "$out" ;; esac
printf 'a/f email nothex reason\n' >"$work/badallow"
scan --allow "$work/badallow" "$d"
check "malformed list" 2 "$status"
entry "(name)" deny-list "$denied" >"$work/denyallow"
scan --allow "$work/denyallow" "$work/filename"
check "deny list hits cannot be listed" 1 "$status"

# gitleaks findings and go.sum, with a stand-in that reports every STUBHIT line.
cat >"$work/hits" <<'STUB'
#!/bin/sh
while [ $# -gt 0 ]; do [ "$1" = --report-path ] && report="$2"; [ "$1" = dir ] && dir="$2"; shift; done
printf '[' >"$report"
sep=""
grep -n STUBHIT "$dir"/* /dev/null | while IFS=: read -r file line _; do
	printf '%s\n {\n  "RuleID": "stub",\n  "StartLine": %s,\n  "Secret": "STUBVALUE",\n  "File": "%s"\n }' "$sep" "$line" "$file" >>"$report"
	sep=,
done
printf ']\n' >>"$report"
grep -q '"stub"' "$report" && exit 3
exit 0
STUB
chmod +x "$work/hits"
sum="github.com/STUBHIT/x v1.0.0 h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWG3hSuFUx="
gosum() { # NAME PATH LINE EXPECTED
	repo "$1"
	mkdir -p "$d/$(dirname "$2")"
	printf '%s\n' "$3" >"$d/$2"
	commit "$d" "chore: add"
	HUB_PUBLISH_GITLEAKS="$work/hits" scan "$d"
	check "$1" "$4" "$status"
}
gosum "go.sum line" go.sum "$sum" 0
gosum "same line in another file" other.sum "$sum" 1
gosum "go.sum of a subdirectory" sub/go.sum "$sum" 1
gosum "go.sum line with more on it" go.sum "$sum password=x" 1
gosum "gitleaks value" a.txt "STUBHIT" 1
entry a.txt gitleaks:stub STUBVALUE >"$work/allowstub"
HUB_PUBLISH_GITLEAKS="$work/hits" scan --allow "$work/allowstub" "$d"
check "listed gitleaks value" 0 "$status"
cp "$d/a.txt" "$d/b.txt"
HUB_PUBLISH_GITLEAKS="$work/hits" scan --allow "$work/allowstub" "$d"
check "listed gitleaks value in another file" 1 "$status"

# ---- publish-prepare.sh, on a copy of the scripts in a made-up repository ----
src="$work/src"
git init -q "$src"
mkdir -p "$src/scripts" "$src/docs/reviews"
program "$src"
printf '# comment\n\ndocs/reviews\nsecret-plan.md\n' >"$src/scripts/publish-exclude.txt"
echo readme >"$src/README.md"
echo internal >"$src/docs/reviews/r.md"
echo internal >"$src/secret-plan.md"
echo ignored >"$src/kept.log"
printf '*.log\n' >"$src/.gitignore"
printf 'run\n' >"$src/hub" && chmod +x "$src/hub"
(export GIT_AUTHOR_EMAIL="$private" GIT_COMMITTER_EMAIL="$private" && commit "$src" "chore: private history")
echo untracked >"$src/untracked.txt"

prepare() {
	out="$(cd "$work" && bash "$src/scripts/publish-prepare.sh" "$@" 2>&1)"
	status=$?
}

prepare target --name "New Name" --email "$noreply"
check "prepare" 0 "$status"
t="$work/target"
check "one commit" 1 "$(git -C "$t" rev-list --all --count)"
check "identity" "New Name $noreply New Name $noreply" "$(git -C "$t" log -1 --format='%an %ae %cn %ce')"
check "branch" main "$(git -C "$t" symbolic-ref --short HEAD)"
check "files" ".gitignore README.md cmd/publishcheck/main.go cmd/publishcheck/scan.go go.mod go.sum hub kept.log scripts/publish-check.sh scripts/publish-exclude.txt scripts/publish-prepare.sh" \
	"$(git -C "$t" ls-files | LC_ALL=C sort | tr '\n' ' ' | sed 's/ $//')"
check "executable bit" 100755 "$(git -C "$t" ls-files -s hub | cut -c1-6)"
check "no remote" "" "$(git -C "$t" remote)"

prepare target --name N --email "$noreply"
check "target not empty" 2 "$status"
prepare noargs --email "$noreply"
check "name is required" 2 "$status"
prepare noargs --name N
check "email is required" 2 "$status"
prepare forced --name N --email "n${at}somewhere.net"
check "private address refused" 2 "$status"
check "nothing created" no "$([ -e "$work/forced" ] && echo yes || echo no)"
prepare forced --name N --email "n${at}somewhere.net" --force
check "private address forced" 0 "$status"
prepare "$src/inside" --name N --email "$noreply"
check "target inside the source" 2 "$status"

printf '%s\n' "$private" >"$src/README.md"
(commit "$src" "docs: leak")
prepare leaking --name N --email "$noreply"
check "leak stops prepare" 1 "$status"
out="$(unset HUB_PUBLISH_DENY && bash "$src/scripts/publish-prepare.sh" "$work/nolist" --name N --email "$noreply" 2>&1)"
check "prepare requires the deny list" 2 "$?"
check "prepare without a list creates nothing" no "$([ -e "$work/nolist" ] && echo yes || echo no)"

[ "$failed" = 0 ] && echo "publish-check: all tests passed"
exit "$failed"
