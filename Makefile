.PHONY: test kernel-test gateway-test vet kernel-vet gateway-vet build kernel-build cli-build gateway-build quickstart verify-container-build verify-kernel-container-build verify-gateway-container-build verify-image-signature

IMAGE_TAG ?= relay-go:local
GATEWAY_IMAGE_TAG ?= relay-provider-gateway:local
GATEWAY_SKIP_BUILD ?= 0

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

build: kernel-build cli-build gateway-build

kernel-build:
	go build -o relay-kernel ./cmd/relay-kernel

cli-build:
	go build -o relay ./cmd/relay

gateway-build:
	cd provider-gateway && go build -o relay-provider-gateway ./cmd/relay-provider-gateway

quickstart: build
	./scripts/quickstart.sh

verify-container-build: verify-kernel-container-build verify-gateway-container-build

verify-kernel-container-build:
	./scripts/verify-container-build.sh

verify-gateway-container-build:
	IMAGE_TAG="$(GATEWAY_IMAGE_TAG)" SKIP_BUILD="$(GATEWAY_SKIP_BUILD)" provider-gateway/scripts/verify-container-build.sh

verify-image-signature:
	./scripts/verify-image-signature.sh
