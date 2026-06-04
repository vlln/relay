.PHONY: test build verify-container-build

IMAGE_TAG ?= relay-go:local

test:
	go test ./...

build:
	go build -o relay-kernel ./cmd/relay-kernel

verify-container-build:
	./scripts/verify-container-build.sh
