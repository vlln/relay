.PHONY: test kernel-test gateway-test vet kernel-vet gateway-vet build kernel-build gateway-build verify-container-build verify-image-signature

IMAGE_TAG ?= relay-go:local

test: kernel-test gateway-test

kernel-test:
	go test ./...

gateway-test:
	cd provider-gateway && go test ./...

vet: kernel-vet gateway-vet

kernel-vet:
	go vet ./...

gateway-vet:
	cd provider-gateway && go vet ./...

build: kernel-build gateway-build

kernel-build:
	go build -o relay-kernel ./cmd/relay-kernel

gateway-build:
	cd provider-gateway && go build -o relay-provider-gateway ./cmd/relay-provider-gateway

verify-container-build:
	./scripts/verify-container-build.sh

verify-image-signature:
	./scripts/verify-image-signature.sh
