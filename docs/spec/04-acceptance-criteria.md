# Relay v3 Acceptance Criteria

Relay v3 is accepted only when every invariant below passes under `go test -count=1 -race ./tests/conformance/... ./tests/boundary/...`, cross-compilation (`linux/darwin/windows`), and open-world verification:

1. **Layer 0 Purity**: `internal/{trace,profile,compiler,provider,kernel}` contains zero `os/exec` imports; `internal/kernel` imports zero `os`, `os/exec`, `syscall`, or `time`; `internal/*_test.go` count is strictly `0`.
2. **OS-Agnostic v3 `EffectiveProfile`**: `manifest.json` (`version: 3`, strict unknown-field rejection) contains only LLM-facing fields and `ToolDeclaration` schemas; tampered profiles fail closed on session resume and `relay project`.
3. **Pure Effect-Yielding Loop & Wire Atomicity**: `run` yields `turn_end(status="awaiting_tool", pending_tool_uses=[...])` without draining deferred mailbox observations ahead of `observation(source="tool")`; crash reopen exposes `ready.pending_tool_uses`; partial `tool_result` recovery preserves answered results and synthesizes `interrupted` only for missing IDs.
4. **3 Direct Streaming Providers**: `anthropic`, `openai_chat`, and `openai_responses` stream `text`, `thinking`, and `tool_use` argument deltas with non-colliding block indices, fail closed on malformed/truncated `tool_call` JSON, and omit unsigned `thinking` blocks on Anthropic wire after `relay fork`.
5. **Layer 1 Runtime Resilience**: Built-in local tools (`bash`, `read_file`, `write_file`) and external `resident-jsonl` tools enforce `call_id` matching, LSP-style soft cancel with grace-period fallback, malformed-JSON resync, `ApprovalFunc` gating, and zero process-group leaks under `SIGHUP`/`SIGTERM`/`SIGINT`/`SIGKILL`.
6. **Outer Kit & Single-Binary CLI**: `relay rpc` (pure Layer 0), `relay chat` (Layer 0 + Layer 1 + Herdr sync), `ext/relay-tool-shell` (with v3 soft cancel), and `ext/relay-compact` (skipping `awaiting_tool` actions) all pass without importing `internal/kernel`.
