# Convenience targets for local development. Release automation lives in
# .goreleaser.yaml and .github/workflows/release.yml, not here.
GO ?= go
GORELEASER ?= goreleaser

GO_FILES := $(shell find . -name '*.go' -type f \
	-not -path './.git/*' -not -path './.venv/*' \
	-not -path './bin/*' -not -path './dist/*')

.PHONY: build fmt fmt-check vet test test-race e2e-fake snapshot check clean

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

# Local GoReleaser snapshot; never publishes. Requires goreleaser v2 on PATH.
snapshot:
	$(GORELEASER) release --snapshot --clean --skip=publish

check: fmt-check vet test-race build

clean:
	rm -rf bin dist
