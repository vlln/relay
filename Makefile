.PHONY: test build verify-container-build verify-image-signature

IMAGE_TAG ?= relay-go:local

test:
	go test ./...

build:
	go build -o relay-kernel ./cmd/relay-kernel

verify-container-build:
	./scripts/verify-container-build.sh

verify-image-signature:
	./scripts/verify-image-signature.sh
