.PHONY: test vet build build-ext

test:
	go test -count=1 -race ./tests/conformance/... ./tests/boundary/...

vet:
	go vet ./...

build:
	go build -o relay ./cmd/relay

build-ext:
	go build -o bin/relay-tool-shell ./ext/relay-tool-shell
	go build -o bin/relay-compact ./ext/relay-compact
	go build -o bin/relay-mcp ./ext/relay-mcp
	go build -o bin/relay-acp ./ext/relay-acp
