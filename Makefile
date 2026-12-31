# Developer shortcuts. Operating an installation is done with ./hub.
.PHONY: fmt vet test race build cross shellcheck release

fmt:
	gofmt -l -w cmd internal

vet:
	go vet ./...

# Needs HUB_TEST_DATABASE_URL pointing at a PostgreSQL 18 superuser.
test:
	go test ./...
	bash scripts/hub-test.sh
	bash scripts/i18n-test.sh
	bash scripts/publish-check-test.sh

race:
	go test -race ./...

build:
	CGO_ENABLED=0 go build -trimpath -o bin/hubd ./cmd/hubd

cross:
	for t in linux/arm64 linux/amd64 darwin/arm64; do \
		CGO_ENABLED=0 GOOS=$${t%/*} GOARCH=$${t#*/} go build -trimpath -o bin/hubd-$${t%/*}-$${t#*/} ./cmd/hubd || exit 1; \
	done

shellcheck:
	shellcheck -x -S warning hub scripts/*.sh scripts/hub.d/*.sh scripts/i18n/*.sh compose/*.sh deploy/*/*.sh

release:
	scripts/build-release.sh $(VERSION)
