#!/usr/bin/env bash
# Local gate: build for all targets, format, vet, tests, secret and debug scan.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
fail=0
step() { printf '%-9s' "$1:"; shift; if out=$("$@" 2>&1); then echo OK; else echo FAIL; echo "$out" | tail -40; fail=1; fi; }
targets() { for t in linux/arm64 linux/amd64 darwin/arm64; do GOOS=${t%/*} GOARCH=${t#*/} CGO_ENABLED=0 go build -o /dev/null ./cmd/... || return 1; done; }
fmt() { local o; o=$(gofmt -l cmd internal); [ -z "$o" ] || { echo "$o"; return 1; }; }
secrets() { ! git grep -nIE --untracked '(sk-ant-[a-zA-Z0-9]|AGE-SECRET-KEY-1[A-Z0-9]|BEGIN (RSA |EC |OPENSSH )?PRIVATE KEY|eyJhbGciOi[A-Za-z0-9_-]{20})' -- . ':!*_test.go' ':!scripts/verify.sh'; }
debug() { ! git grep -nE --untracked '(fmt\.Println\("DEBUG|console\.log|spew\.)' -- '*.go' '*.js'; }
step Build targets; step Format fmt; step Vet go vet ./...
step Tests go test -coverprofile=/tmp/hub-cover.$$ ./...
[ -s /tmp/hub-cover.$$ ] && go tool cover -func=/tmp/hub-cover.$$ | tail -1; rm -f /tmp/hub-cover.$$
# Alone: with the other packages running the times say nothing about the Hub.
step Speed env HUB_TEST_PERF=1 go test -count=1 -p 1 -run Performance ./internal/memory ./internal/search
# The script of the search box needs a JavaScript runtime; nothing else does.
if command -v node >/dev/null 2>&1; then
	step Browser node --test internal/ui/search.test.mjs internal/ui/refresh.test.mjs
else
	printf '%-9sSKIPPED, no node: internal/ui/static/search.js was NOT tested (see docs/testing.md)\n' Browser:
fi
step Secrets secrets; step Debug debug
git status --short | head -40
[ $fail = 0 ] && echo "VERIFICATION: PASS" || { echo "VERIFICATION: FAIL"; exit 1; }
