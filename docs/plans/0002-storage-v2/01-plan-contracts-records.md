---
title: Plan 01 — contracts：record/manifest 类型化 struct
description: 在 internal/contracts 定义 v2 类型化 record（5 种 payload）与 manifest struct，JSON round-trip 测试钉住字段契约（AR-001/AR-002 编译期部分）。
type: plan
status: pending
created: 2026-07-28T13:10:00Z
---

# Plan 01: contracts record/manifest 类型化

## Context

ADR-0002 决策：record 以 Go struct 定义于 `internal/contracts`，共同字段 `{id, type, timestamp}`，删除 parentId，5 种 type（message / compaction / branch_summary / model_change / model_options_change）；manifest.json 字段 `{sessionId, createdAt, cwd, name?, lineage?, HEAD{branch, recordId}, branches}`。现状 `internal/contracts/types.go:21-30` 为字符串常量 + `map[string]any`。

## Request

新增 `internal/contracts/record.go`（或同包合适文件）：

- `Record` struct：`{ID, Type, Timestamp}` + 各 payload 字段内联（JSON tag 与 ADR 字段名一致）。
- 5 种 record type 常量与 payload 结构：
  - `message{role, content, model?, usage?, stopReason?, responseId?, cacheUsage?, diagnostics?, errorMessage?}`
  - `compaction{summary, firstKeptEntryId, tokensBefore, messageCountBefore, model?, details?}`
  - `branch_summary{summary, fromId, details?}`
  - `model_change{model, contextWindow?}`
  - `model_options_change{options}`
- `Manifest` struct：`{SessionID, CreatedAt, Cwd, Name?, Lineage?{ParentSession, AtRecordID}, HEAD{Branch, RecordID *string}, Branches map[string]BranchEntry{ParentBranch, ParentRecordID}}`。HEAD.recordID 三态用 `*string`（nil=null / 指向空串=分支起点 / 其他）。
- JSON 序列化形状与 ADR-0002 表逐字段一致（omitempty 规则与现状 events.jsonl 输出习惯对齐）。

## Output Format

代码 + 单测（`internal/contracts/record_test.go`）：5 种 type 的 marshal/unmarshal round-trip；可选字段省略与保留；HEAD.recordId 三态 JSON 表达（`null` / `""` / 值）round-trip；未知 type 反序列化返回错误（AC-0001-E-1 运行期兜底）。

## Constraints

- 纯新增，不改动现有 `KernelEventType*` 常量与任何消费方（旧模型并行存活到 Plan 03）。
- 零第三方依赖，仅标准库 `encoding/json`。
- message payload 的嵌套结构（usage/cacheUsage/diagnostics/options）与现状 events.jsonl 实际写出的字段对齐——先读 `internal/session/recorder.go` 与 `internal/contracts/types.go` 现状字段再定 struct，不凭 ADR 表格臆造嵌套形状。

## Checkpoint

`go test ./internal/contracts/` 全绿；`go build ./...` 通过；新增类型无任何旧代码引用（纯增量）。

## Steps

1. 读现状字段形状：contracts/types.go、session/recorder.go、projector.go、compaction.go 中各类 event 的实际字段。
2. TDD：先写 record_test.go（round-trip + 三态 + 未知 type）。
3. 实现 record.go（Record/Manifest/BranchEntry/Lineage/HEAD + 5 payload）。
4. 跑 `go test ./internal/contracts/` + `go vet` + gofmt。
