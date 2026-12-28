VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/tupora/tp-tuner/internal/cli.version=$(VERSION)

.PHONY: build test lint

build:
	go build -ldflags "$(LDFLAGS)" -o bin/tp-tuner ./cmd/tp-tuner

test:
	go test ./...

lint:
	golangci-lint run
