.PHONY: test relay-test gateway-test vet relay-vet gateway-vet build relay-build gateway-build quickstart verify-container-build verify-relay-container-build verify-gateway-container-build verify-image-signature

IMAGE_TAG ?= relay:local
GATEWAY_IMAGE_TAG ?= relay-provider-gateway:local
GATEWAY_SKIP_BUILD ?= 0

test: relay-test gateway-test

relay-test:
	go test ./...

gateway-test:
	cd provider-gateway && go test ./...

vet: relay-vet gateway-vet

relay-vet:
	go vet ./...

gateway-vet:
	cd provider-gateway && go vet ./...

build: relay-build gateway-build

relay-build:
	go build -o relay ./cmd/relay

gateway-build:
	cd provider-gateway && go build -o relay-provider-gateway ./cmd/relay-provider-gateway

quickstart: build
	./scripts/quickstart.sh

verify-container-build: verify-relay-container-build verify-gateway-container-build

verify-relay-container-build:
	./scripts/verify-container-build.sh

verify-gateway-container-build:
	IMAGE_TAG="$(GATEWAY_IMAGE_TAG)" SKIP_BUILD="$(GATEWAY_SKIP_BUILD)" provider-gateway/scripts/verify-container-build.sh

verify-image-signature:
	./scripts/verify-image-signature.sh
