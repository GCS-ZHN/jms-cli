# Convenience targets for local development. Release automation lives in
# .goreleaser.yaml and .github/workflows/release.yml, not here.
GO ?= go
GORELEASER ?= goreleaser

GO_FILES := $(shell find . -name '*.go' -type f \
	-not -path './.git/*' \
	-not -path './bin/*' -not -path './dist/*')

.PHONY: build fmt fmt-check vet test test-race e2e-fake windows-compile-check snapshot check clean

build:
	$(GO) build -o bin/jms ./cmd/jms

fmt:
	gofmt -w $(GO_FILES)

fmt-check:
	@out=$$(gofmt -l $(GO_FILES)); \
	if [ -n "$$out" ]; then echo "$$out"; echo "gofmt needed"; exit 1; fi

vet:
	$(GO) vet ./...

# CI=1 keeps the real OS-keyring integration test skipped and leaves the
# e2e package inert. Run it on a desktop without CI=1 only when you intend to
# exercise the real keyring on an isolated test service.
test:
	CI=1 $(GO) test ./...

test-race:
	CI=1 $(GO) test -race ./...

# Local fake protocol/regression checks only; NOT acceptance evidence.
e2e-fake:
	JMS_E2E=1 $(GO) test ./e2e -run '^TestFake'

# Cross-compile every package and test binary for the Windows client. This
# only proves compilation; it does not execute Windows tests or acceptance.
# The CI windows-latest job runs the tests on a real Windows runner.
windows-compile-check:
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 $(GO) vet ./...
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 $(GO) build ./...
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 $(GO) test -exec=/usr/bin/true ./...

# Local GoReleaser snapshot; never publishes. Requires goreleaser v2 on PATH.
snapshot:
	$(GORELEASER) release --snapshot --clean --skip=publish

check: fmt-check vet test-race build

clean:
	rm -rf bin dist
