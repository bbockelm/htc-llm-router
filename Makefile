GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build workers test test-short testdata lint clean

all: build workers

build: ## Programs for this machine
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/ ./cmd/...

workers: ## The worker for every kind of execute machine
	for p in linux/arm64 linux/amd64 darwin/arm64; do \
	  CGO_ENABLED=0 GOOS=$${p%/*} GOARCH=$${p#*/} $(GO) build -trimpath -ldflags '$(LDFLAGS)' \
	    -o bin/htc-llm-worker-$${p%/*}-$${p#*/} ./cmd/htc-llm-worker || exit 1; done

test: testdata ## All tests; the HTCondor ones are skipped without condor_master in PATH
	HTC_LLM_TEST_TINY_GGUF=$(CURDIR)/testdata/stories260K.gguf $(GO) test -race ./...

test-short:
	$(GO) test -race -short ./...

# A 1.2 MB llama model for TestHTCondorLlamaCpp.
TINY_GGUF_URL    := https://huggingface.co/ggml-org/models/resolve/main/tinyllamas/stories260K.gguf
TINY_GGUF_SHA256 := 270cba1bd5109f42d03350f60406024560464db173c0e387d91f0426d3bd256d

testdata: testdata/stories260K.gguf

testdata/stories260K.gguf:
	mkdir -p testdata
	curl -fsSL -o $@.tmp $(TINY_GGUF_URL)
	echo "$(TINY_GGUF_SHA256)  $@.tmp" | shasum -a 256 -c - >/dev/null
	mv $@.tmp $@

lint:
	golangci-lint run ./...

clean:
	rm -rf bin
