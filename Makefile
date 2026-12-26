.PHONY: guard vet test fuzz downstream-check bench pareto test-lock tlc build build-ext build-ext-standalone cross-check all

# Layer 0 Pareto complexity ratchet (raise only with explicit justification).
L0_MAX_SLOC ?= 1230
L0_MAX_API_CROSS ?= 118
VERSION ?= 3.0.0-dev
BUILDFLAGS ?= -trimpath
LDFLAGS ?= -s -w -X relay/ext/toolhost.Version=$(VERSION)

guard:
	@! grep -q '^require' go.mod || (echo "ERROR: go.mod must have zero third-party dependencies" && exit 1)
	@test -z "$$(find cmd ext internal pkg -name '*_test.go' 2>/dev/null)" || (echo "ERROR: *_test.go must live under tests/" && exit 1)
	@! grep -rn '"os/exec"' internal/ pkg/ ext/driver/ || (echo "ERROR: os/exec is forbidden in Layer 0 Core and ext/driver" && exit 1)
	@! grep -rn '"net/http"' internal/ pkg/ ext/driver/ || (echo "ERROR: net/http is forbidden in Layer 0 Core and ext/driver" && exit 1)
	@! grep -rn '"os"' internal/ pkg/ ext/driver/ || (echo "ERROR: os is forbidden in Layer 0 Core and ext/driver (must remain WASM-pure)" && exit 1)
	@! grep -rn '"syscall"' internal/ pkg/ ext/driver/ || (echo "ERROR: syscall is forbidden in Layer 0 Core and ext/driver (must remain WASM-pure)" && exit 1)
	@! grep -rn '"time"' internal/ pkg/ || (echo "ERROR: time is forbidden in Layer 0 Core (must remain purely deterministic)" && exit 1)
	@! grep -rn '"crypto/rand"' internal/ pkg/ || (echo "ERROR: crypto/rand is forbidden in Layer 0 Core (must remain purely deterministic)" && exit 1)
	@! grep -rnE '"\.\./\.\./' tests/ --include='*.go' || (echo "ERROR: hardcoded ../../ paths forbidden in tests/; use testutil.BuildBinary or testutil.RepoRoot()" && exit 1)
	@for d in tests/*/; do base=$$(basename "$$d"); case "$$base" in unit|integration|conformance|verification|bench|testutil) ;; *) echo "ERROR: invalid tests/ subdir: $$base" && exit 1;; esac; done
	@for d in tests/unit/*/; do b=$$(basename "$$d"); m=$$(echo "$$b" | tr '_' '-'); [ "$$b" = "pkg_relay" ] && m="pkg/relay"; [ -d "internal/$$m" ] || [ -d "ext/$$m" ] || [ -d "$$m" ] || (echo "ERROR: tests/unit/$$b has no matching module" && exit 1); done
	@! grep -rn '<runtime event=' ext/ cmd/ --exclude='toolhost.go' || (echo "ERROR: construct <runtime event=...> only via ext/toolhost.FormatControlEventAttrs" && exit 1)
	@! grep -rn 'json:"is_error"' ext/ --exclude='toolhost.go' --exclude='process.go' || (echo "ERROR: resident-jsonl servers must use ext/toolhost.Serve instead of custom framing" && exit 1)
	@! grep -rn 'FirstKeptID' ext/ cmd/ --exclude-dir=store --exclude-dir=rpc || (echo "ERROR: compaction projection must delegate to trace.Project instead of manual FirstKeptID scans" && exit 1)
	@sloc=$$(cat internal/kernel/*.go internal/trace/*.go internal/profile/*.go pkg/relay/*.go | grep -cve '^\s*$$' -e '^\s*//' || true); 	test "$$sloc" -le "$(L0_MAX_SLOC)" || (echo "ERROR: Layer 0 L_sloc=$$sloc exceeds ratchet $(L0_MAX_SLOC)" && exit 1)
	@api_cross=$$(go run ./tools/pareto-l | sed -n 's/.*L_api_cross=\([0-9]*\).*/\1/p'); 	test -n "$$api_cross" && test "$$api_cross" -le "$(L0_MAX_API_CROSS)" || (echo "ERROR: Layer 0 L_api_cross=$$api_cross exceeds ratchet $(L0_MAX_API_CROSS)" && exit 1)
	@go run ./tools/check-invariants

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
	@cd docs/spec && for bug in none cross_branch_compaction dangling_blob stale_awaiting_tool mailbox_while_idle_no_tool; do \
		cfg=$$(mktemp ./mutant.XXXXXX.cfg); \
		printf 'SPECIFICATION MutantSpec\nCONSTANTS\n  MaxEntries = 3\n  MaxBranches = 2\n  MaxMailbox = 1\n  MaxBlobs = 1\n  Bug = "%s"\nINVARIANTS\n  TypeOK\n  BranchTopologyInv\n  BlobClosureInv\n  CompactionCausalInv\n  PendingToolsExactInv\n  QuiescenceInv\n' "$$bug" > "$$cfg"; \
		if [ "$$bug" = "none" ]; then \
			java -XX:+UseParallelGC -cp "$(TLA2TOOLS)" tlc2.TLC -workers auto -cleanup -config "$$cfg" KernelMutants.tla >/dev/null || { rm -f "$$cfg"; echo "ERROR: KernelMutants(none) failed"; exit 1; }; \
		else \
			if java -XX:+UseParallelGC -cp "$(TLA2TOOLS)" tlc2.TLC -workers auto -cleanup -config "$$cfg" KernelMutants.tla >/dev/null 2>&1; then \
				rm -f "$$cfg"; echo "ERROR: mutant $$bug was NOT rejected by TLC"; exit 1; \
			fi; \
		fi; \
		rm -f "$$cfg" KernelMutants_TTrace_*; \
		echo "tlc mutant check OK: $$bug"; \
	done
	TLA2TOOLS="$(TLA2TOOLS)" go test -v -count=1 -race -run TestTLAKernelTraceValidation ./tests/verification/...

build:
	CGO_ENABLED=0 go build $(BUILDFLAGS) -ldflags "$(LDFLAGS)" -o relay ./cmd/relay

build-ext: build
	@mkdir -p bin
	@for p in relay-tool-shell relay-tool-fs relay-tool-pi relay-tool-pty relay-tool-subagent relay-tool-web relay-compact relay-mcp relay-acp; do \
		ln -sf ../relay "bin/$$p"; \
	done

build-ext-standalone:
	@mkdir -p bin
	@for p in relay-tool-shell relay-tool-fs relay-tool-pi relay-tool-pty relay-tool-subagent relay-tool-web relay-compact relay-mcp relay-acp; do \
		go build $(BUILDFLAGS) -ldflags "$(LDFLAGS)" -o "bin/$$p" "./ext/$$p"; \
	done

cross-check:
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	for osarch in linux/amd64 darwin/arm64 windows/amd64; do \
		goos=$${osarch%/*}; goarch=$${osarch#*/}; ext=""; \
		[ "$$goos" = "windows" ] && ext=".exe"; \
		CGO_ENABLED=0 GOOS=$$goos GOARCH=$$goarch go build -o "$$tmp/relay-$$goos$$ext" ./cmd/relay; \
		for p in relay-tool-shell relay-tool-fs relay-tool-pi relay-tool-pty relay-tool-subagent relay-tool-web relay-compact relay-mcp relay-acp; do \
			CGO_ENABLED=0 GOOS=$$goos GOARCH=$$goarch go build -o "$$tmp/$$p-$$goos$$ext" "./ext/$$p"; \
		done; \
	done; \
	GOOS=js GOARCH=wasm go build ./internal/kernel ./internal/trace ./internal/profile ./pkg/relay ./ext/driver; \
	GOOS=wasip1 GOARCH=wasm go build ./internal/kernel ./internal/trace ./internal/profile ./pkg/relay ./ext/driver; \
	echo "Cross-check passed (30 binaries across linux/darwin/windows + js/wasm & wasip1/wasm L0/driver build)."

test-lock:
	@test -z "$$(git diff --name-only -- tests/)" || (echo "ERROR: tests/ modified during optimization loop (reward-hacking gate)" && git diff --name-only -- tests/ && exit 1)

pareto:
	@echo "=== L (Description Length: internal/{kernel,trace,profile} + pkg/relay) ==="
	@sloc=$$(cat internal/kernel/*.go internal/trace/*.go internal/profile/*.go pkg/relay/*.go | grep -cve '^\s*$$' -e '^\s*//' || true); \
	gzip_bytes=$$(cat internal/kernel/*.go internal/trace/*.go internal/profile/*.go pkg/relay/*.go | gzip -9 | wc -c); \
	echo "L_sloc=$$sloc L_gzip_bytes=$$gzip_bytes"
	@go run ./tools/pareto-l
	@echo "=== T & S (Multi-Scale N=1e2, 1e4) ==="
	go test -run=^$$ -bench='BenchmarkPareto(ColdOpen|Append|ProjectCompacted)$$' -benchmem -benchtime=300ms ./tests/bench/...
	@echo "=== T & S (Multi-Scale N=1e6) ==="
	go test -run=^$$ -bench='BenchmarkPareto.*1M$$' -benchmem -benchtime=1x ./tests/bench/...
	@echo "=== S_disk & I/O (Multi-Scale N=1e2, 1e4, 1e6) ==="
	go test -run=^$$ -bench='BenchmarkParetoIO_(ColdOpen|Append)$$' -benchtime=300ms ./tests/bench/...
	go test -run=^$$ -bench='BenchmarkParetoIO_ColdOpen1M$$' -benchtime=1x ./tests/bench/...

FUZZTIME ?= 3s
fuzz:
	go test -run=^$$ -fuzz=FuzzTraceOpenAndProject -fuzztime=$(FUZZTIME) ./tests/unit/trace/...
	go test -run=^$$ -fuzz=FuzzMemStoreEquivalence -fuzztime=$(FUZZTIME) ./tests/unit/trace/...
	go test -run=^$$ -fuzz=FuzzTraceOpenTearSafe -fuzztime=$(FUZZTIME) ./tests/verification/...
	go test -run=^$$ -fuzz=FuzzRPCFrameHandling -fuzztime=$(FUZZTIME) ./tests/verification/...
	go test -run=^$$ -fuzz=FuzzProviderSSEAndToolJSON -fuzztime=$(FUZZTIME) ./tests/unit/kernel/...
	go test -run=^$$ -fuzz=FuzzManifestLoadStrict -fuzztime=$(FUZZTIME) ./tests/unit/kernel/...
	go test -run=^$$ -fuzz=FuzzProviderAllProtocolsSSE -fuzztime=$(FUZZTIME) ./tests/unit/provider/...
	go test -run=^$$ -fuzz=FuzzProviderRetryAfterHeader -fuzztime=$(FUZZTIME) ./tests/unit/provider/...
	go test -run=^$$ -fuzz=FuzzDriverRetryDelay -fuzztime=$(FUZZTIME) ./tests/unit/driver/...
	go test -run=^$$ -fuzz=FuzzDriverEventQueueCoalescing -fuzztime=$(FUZZTIME) ./tests/unit/driver/...
	go test -run=^$$ -fuzz=FuzzRelayForkOnArbitrarySessionJSONL -fuzztime=$(FUZZTIME) ./tests/unit/pkg_relay/...

DOWNSTREAM_JOSHBOT ?= ../joshbot
downstream-check:
	@test -d "$(DOWNSTREAM_JOSHBOT)" || (echo "ERROR: downstream repo not found at $(DOWNSTREAM_JOSHBOT)" && exit 1)
	cd "$(DOWNSTREAM_JOSHBOT)" && go vet ./internal/relaycore/... ./cmd/joshbot/...
	cd "$(DOWNSTREAM_JOSHBOT)" && go test -count=1 -race ./internal/relaycore/...
	cd "$(DOWNSTREAM_JOSHBOT)" && go test -count=1 -race -run "TestRelayEngine|TestRelayBlackBox" ./cmd/joshbot/...

all: guard vet build build-ext test
