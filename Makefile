BINARY  := dockersockbridge
# Without the leading "v", like the version GoReleaser puts into release builds.
VERSION ?= $(or $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//'),dev)

.PHONY: build test lint mocks fix

build:
	go build -ldflags "-X main.version=$(VERSION)" -o bin/$(BINARY) ./cmd/dockersockbridge

test:
	go test -race ./...

lint:
	golangci-lint run

mocks:
	mockery

fix:
	go fix -diff ./...
