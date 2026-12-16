.PHONY: guard vet test bench pareto test-lock tlc build build-ext cross-check all

guard:
	@! grep -q '^require' go.mod || (echo "ERROR: go.mod must have zero third-party dependencies" && exit 1)
	@test -z "$$(find cmd ext internal pkg -name '*_test.go' 2>/dev/null)" || (echo "ERROR: *_test.go must live under tests/" && exit 1)
	@! grep -rn '"os/exec"' internal/ || (echo "ERROR: os/exec is forbidden in Layer 0 Core" && exit 1)
	@! grep -rnE '"\.\./\.\./' tests/ --include='*.go' || (echo "ERROR: hardcoded ../../ paths forbidden in tests/; use testutil.BuildBinary or testutil.RepoRoot()" && exit 1)
	@for d in tests/*/; do base=$$(basename "$$d"); case "$$base" in unit|integration|conformance|verification|bench|testutil) ;; *) echo "ERROR: invalid tests/ subdir: $$base" && exit 1;; esac; done
	@for d in tests/unit/*/; do b=$$(basename "$$d"); m=$$(echo "$$b" | tr '_' '-'); [ "$$b" = "pkg_relay" ] && m="pkg/relay"; [ -d "internal/$$m" ] || [ -d "ext/$$m" ] || [ -d "$$m" ] || (echo "ERROR: tests/unit/$$b has no matching module" && exit 1); done

vet:
	go vet ./...

test:
	go test -count=1 -race ./tests/...
	cd tests/integration/external_pkg && go test -count=1 -race ./...

bench:
	go test -run=^$$ -bench=BenchmarkSessionV3 -benchmem -benchtime=500ms ./tests/bench/...

TLA2TOOLS ?= /tmp/tla2tools.jar
tlc:
	@test -f "$(TLA2TOOLS)" || (echo "ERROR: $(TLA2TOOLS) not found" && exit 1)
	cd docs/spec && java -XX:+UseParallelGC -cp "$(TLA2TOOLS)" tlc2.TLC -workers auto -cleanup kernel.tla

build:
	go build -o relay ./cmd/relay

build-ext:
	@mkdir -p bin
	go build -o bin/relay-tool-shell ./ext/relay-tool-shell
	go build -o bin/relay-tool-fs ./ext/relay-tool-fs
	go build -o bin/relay-tool-pty ./ext/relay-tool-pty
	go build -o bin/relay-tool-subagent ./ext/relay-tool-subagent
	go build -o bin/relay-tool-web ./ext/relay-tool-web
	go build -o bin/relay-compact ./ext/relay-compact
	go build -o bin/relay-mcp ./ext/relay-mcp
	go build -o bin/relay-acp ./ext/relay-acp

cross-check:
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	for osarch in linux/amd64 darwin/arm64 windows/amd64; do \
		goos=$${osarch%/*}; goarch=$${osarch#*/}; ext=""; \
		[ "$$goos" = "windows" ] && ext=".exe"; \
		CGO_ENABLED=0 GOOS=$$goos GOARCH=$$goarch go build -o "$$tmp/relay-$$goos$$ext" ./cmd/relay; \
		for p in relay-tool-shell relay-tool-fs relay-tool-pty relay-tool-subagent relay-tool-web relay-compact relay-mcp relay-acp; do \
			CGO_ENABLED=0 GOOS=$$goos GOARCH=$$goarch go build -o "$$tmp/$$p-$$goos$$ext" "./ext/$$p"; \
		done; \
	done; \
	echo "Cross-check passed (27 binaries across linux/darwin/windows)."

test-lock:
	@test -z "$$(git diff --name-only -- tests/)" || (echo "ERROR: tests/ modified during optimization loop (reward-hacking gate)" && git diff --name-only -- tests/ && exit 1)

pareto:
	@echo "=== L (Description Length: internal/{kernel,trace,provider,profile} + pkg/relay) ==="
	@sloc=$$(cat internal/kernel/*.go internal/trace/*.go internal/provider/*.go internal/profile/*.go pkg/relay/*.go | grep -cve '^\s*$$' -e '^\s*//' || true); \
	gzip_bytes=$$(cat internal/kernel/*.go internal/trace/*.go internal/provider/*.go internal/profile/*.go pkg/relay/*.go | gzip -9 | wc -c); \
	echo "L_sloc=$$sloc L_gzip_bytes=$$gzip_bytes"
	@go run ./tools/pareto-l
	@echo "=== T & S (Multi-Scale N=1e2, 1e4) ==="
	go test -run=^$$ -bench='BenchmarkPareto(ColdOpen|Append|ProjectCompacted)$$' -benchmem -benchtime=300ms ./tests/bench/...
	@echo "=== T & S (Multi-Scale N=1e6) ==="
	go test -run=^$$ -bench='BenchmarkPareto.*1M$$' -benchmem -benchtime=1x ./tests/bench/...
	@echo "=== S_disk & I/O (Multi-Scale N=1e2, 1e4, 1e6) ==="
	go test -run=^$$ -bench='BenchmarkParetoIO_(ColdOpen|Append)$$' -benchtime=300ms ./tests/bench/...
	go test -run=^$$ -bench='BenchmarkParetoIO_ColdOpen1M$$' -benchtime=1x ./tests/bench/...

all: guard vet build build-ext test
