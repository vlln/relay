---
title: 'Relay: A Zero-Copy Causal-DAG Kernel for Deterministic LLM Agent Sessions'
tags:
  - Go
  - Large Language Models
  - Agent Runtimes
  - Formal Verification
  - TLA+
  - Reproducibility
authors:
  - name: Sheng Gao
    orcid: 0009-0006-2878-614X
    affiliation: 1
affiliations:
  - name: University of Chinese Academy of Sciences
    index: 1
date: 19 December 2026
bibliography: paper.bib
---

# Summary

Relay is a zero-dependency Go microkernel for building stateful Large Language Model (LLM) agent runtimes whose conversation histories must remain durable, branchable, and reproducible. It separates core agent state semantics from model transports, storage engines, and user interfaces. All stateful interactions are expressed through four control operations (`append`, `run`, `abort`, and `checkout`) over an append-only causal directed acyclic graph (DAG) paired with an immutable configuration fingerprint. Every outgoing model request is computed as a pure projection of the active root-to-leaf path, allowing researchers and engineers to rewind sessions, spawn parallel rollouts, recover safely from partial crashes, and reproduce historical requests without depending on mutable host state.

# Statement of Need

Interactive coding assistants, tree-search planners [@Yao2023ToT; @Zhou2024LATS], and reinforcement learning (RL) rollout pipelines rely on LLM agents that alternate between reasoning and tool invocations [@Yao2023ReAct]. In practice, existing open-source harnesses frequently couple persistence, tool execution, prompt construction, and interface orchestration inside monolithic processes. This coupling creates three recurring problems for research software:

1. **Tool-call consistency under concurrency and faults:** LLM tool-calling protocols require strict adjacency between a model's tool invocation and the corresponding tool result. Concurrent user inputs, mid-stream cancellations, or partial writes during crashes can break this invariant unless deferral and recovery are enforced directly in the state machine.
2. **Branching overhead:** Rewind, Monte Carlo Tree Search (MCTS), and parallel rollouts fork from interior conversation nodes. Linear logs and copy-on-branch directories incur linear disk amplification per fork and quadratic space across deep trees.
3. **Request reproducibility:** Supervised fine-tuning (SFT), evaluation, and RL attribution require reconstructing the exact request issued at any historical step, independent of local working directories or environment variables.

Replacing a flat log file with an embedded relational database handles indexing, but does not by itself define how concurrent inputs wait during tool execution, when temporary observations expire, or how branched histories stay reproducible when model configurations change. Relay provides a compact, formally specified state kernel that addresses these semantics directly.

# State of the Field

Open-source agent harnesses explore distinct engineering trade-offs. `fx` (`v0.0.21`) [@fx] offers a compact single Zig binary with fast startup and indexing, while `pi` (`v0.73.1`) [@pi] provides lightweight in-file branching via an in-memory pointer (without `fsync` durability on pointer updates) inside a Node.js runtime, and `dsh` (`v0.3.0-rc.4`) [@dsh] adds checksummed `zstd` persistence with automatic partial-write repair. In parallel, DBMS-backed workflow stacks such as DBOS [@Skiadopoulos2022DBOS] provide transactional durable execution at the cost of a database dependency, and memory-tier frameworks such as MemGPT [@Packer2023MemGPT] manage context through model-invoked operations.

Relay complements these systems by following the microkernel and small-scope specification tradition of seL4 [@Klein2009seL4], Raft [@Ongaro2014Raft], and TLA+-verified systems [@Lamport2002TLA; @Newcombe2015AWS; @Hawblitzel2015IronFleet]. Rather than shipping a full workflow engine or database, Relay isolates the core turn state machine in 1,209 lines of pure Go with zero external dependencies and exposes it unchanged to native CLI binaries, embedded hosts, and WebAssembly runtimes.

# Software Design

Relay enforces strict inward dependencies across three layers:

- **Layer 0 (Kernel, 1,209 SLOC, 0 external dependencies):** Excludes OS, network, clock, and randomness imports. Provides the four control operations, pure request projection, non-destructive compaction cuts (`first_kept_id`), ephemeral observation scoping, and an in-memory DAG store (`MemStore`).
- **Layer 1 (Runtime and Driver):** Adds OS-locked append-only branch files, backward summary-tail scanning, atomic `HEAD` updates, append-only branch ancestry (`branches.jsonl`), SSE provider adapters, retry backoff, and declarative profile compilation.
- **Layer 2 (External Hosts and Tools):** Connects standalone tool servers and protocol bridges (MCP, ACP, and compaction) over resident JSONL stdio pipes.

Seven safety invariants (`TypeOK`, `BranchTopologyInv`, `BlobClosureInv`, `CompactionCausalInv`, `WireAtomicityInv`, `PendingToolsExactInv`, and `QuiescenceInv`) are specified in TLA+ (`docs/spec/kernel.tla`) and exhaustively checked with TLC (6,011,207 generated states, 1,631,872 distinct states, search depth 17, zero violations; archived in `docs/spec/tlc-latest.log`). Four deliberate fault mutants in `KernelMutants.tla` are rejected by TLC to confirm the invariants are non-vacuous. Continuous automated gates further run trace replay (`KernelTrace.tla`), differential testing between the persistent store and `MemStore`, 11 native Go fuzz targets, `-race` tests across 20 internal test packages plus an external host module, and cross-platform builds including `js/wasm` and `wasip1/wasm`.

# Research Impact Statement

Relay is currently evaluated and used by the author as a reproducible experimental substrate for studying agent runtime overhead, branching efficiency, and crash-recovery semantics. Reproducible benchmarks in the repository (`benchmarks/evidence/`) compare Relay against `fx 0.0.21` [@fx], `pi 0.73.1` [@pi], and `dsh 0.3.0-rc.4` [@dsh] on identical hardware and deterministic workloads, measuring a 7.69 MiB static binary, 0.289 ms compacted cold opens at $10^6$ events, 335 B fork deltas, 16,290 B disk usage for a 20-level nested branch tree (`deep-tree-latest.json`), a $23.0\times$ disk reduction across 1,000 end-to-end rollouts, and 100/100 fail-closed crash recovery. Additional validation confirms request-level byte equivalence against `pi 0.73.1` on `/v1/chat/completions` and measures 0.013%--0.022% runtime overhead across live streaming LLM calls (`live-api-latest.json`). While external community adoption has not yet been documented, Relay's repository, formal specifications, and deterministic benchmark suite are publicly archived under the MIT License for reuse by systems and agent researchers.

# AI Usage Disclosure

Generative AI coding and writing assistants were used during software refactoring, test scaffolding, documentation editing, and drafting of this paper. All architectural decisions, formal specifications, benchmark designs, experimental measurements, and final text were reviewed, executed, and verified by the author against live tool outputs in the repository.

# References
