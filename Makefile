# Static binaries: modernc SQLite and go-fuse are pure Go.
export CGO_ENABLED = 0
GO ?= go
BIN := bin

.PHONY: build test test-fuse vet e2e clean

build:
	$(GO) build -trimpath -o $(BIN)/ ./cmd/...

vet:
	$(GO) vet ./...
	$(GO) vet -tags fuse ./...

# Unit tests: no FUSE mounts, no network. Safe on a developer machine.
test:
	$(GO) test ./...

# Compile the FUSE mount tests to a binary for the e2e VM.
test-fuse:
	$(GO) test -tags fuse -c -o $(BIN)/fuse.test ./internal/frontend/fuse

# End-to-end test in VMs (test/e2e/README.md).
e2e: build test-fuse
	test/e2e/run.sh

clean:
	rm -rf $(BIN)
