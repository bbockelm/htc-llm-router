GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build workers test test-short lint clean

all: build workers

build: ## Programs for this machine
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/ ./cmd/...

workers: ## The worker for every kind of execute machine
	for p in linux/arm64 linux/amd64 darwin/arm64; do \
	  CGO_ENABLED=0 GOOS=$${p%/*} GOARCH=$${p#*/} $(GO) build -trimpath -ldflags '$(LDFLAGS)' \
	    -o bin/htc-llm-worker-$${p%/*}-$${p#*/} ./cmd/htc-llm-worker || exit 1; done

test: ## All tests; the HTCondor one is skipped without condor_master in PATH
	$(GO) test -race ./...

test-short:
	$(GO) test -race -short ./...

lint:
	golangci-lint run ./...

clean:
	rm -rf bin
