.PHONY: test relay-test vet relay-vet build relay-build quickstart verify-container-build verify-relay-container-build verify-image-signature

IMAGE_TAG ?= relay:local

test: relay-test

relay-test:
	go test ./...

vet: relay-vet

relay-vet:
	go vet ./...

build: relay-build

relay-build:
	go build -o relay ./cmd/relay

quickstart: build
	./scripts/quickstart.sh

verify-container-build: verify-relay-container-build

verify-relay-container-build:
	./scripts/verify-container-build.sh

verify-image-signature:
	./scripts/verify-image-signature.sh
