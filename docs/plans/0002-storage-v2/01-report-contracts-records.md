---
title: Report 01 — contracts record/manifest 类型化
description: Record/Manifest/Head/BranchEntry/Lineage + MessagePayload 类型化 struct 落地，round-trip 与三态测试全绿。
type: report
status: complete
created: 2026-07-28T13:20:00Z
---

# Report 01: contracts record/manifest 类型化

## 交付

- `internal/contracts/record.go`：`Record`（信封 `{id,type,timestamp}` + 5 种 payload 内联字段）、`MessagePayload`、`Manifest`、`Head`（`RecordID *string` 三态）、`BranchEntry`、`Lineage`、`Record.Validate()` 类型白名单。
- `internal/contracts/record_test.go`：5 种 type round-trip、缺席 payload 省略（含 AR-001 禁用键 parentId/targetId/name 断言）、Validate 白名单（拒绝 leaf/session/session_info/空/bogus）、HEAD.recordId 三态 JSON 表达、Manifest round-trip 与可选字段省略。

## AC 对照

| AC | 结果 | 证据 |
|----|------|------|
| AC-0001-E-1（编译期不可构造 + 运行期兜底） | [PASS] | struct 类型即编译期约束；`TestRecordValidateTypes` 覆盖运行期拒绝 |

AC-0001-N-1/N-2 的磁盘写入与字段白名单断言属 Plan 02 存储层写路径，此处仅完成类型基座。

## 设计取舍留档

- 单 struct 内联全部 payload 字段（而非 union 接口）：compaction 与 branch_summary 共享 Summary/Details，Go 无 tagged union，单 struct + omitempty 是零依赖下最简单形状；类型安全性由 Validate + 构造方纪律保证。
- `Content json.RawMessage`：兼容 string 与 content-block 数组两种现状形状，复用 ContextMessage 的解释逻辑。

## 验证

- `go test ./internal/contracts/` ok（0.860s）；`go build ./...` 通过；全仓 `make test` 9 包全绿（纯增量，旧模型不受影响）。
- `go vet` 通过，gofmt 无 diff。

## 关联 Commit

- 代码 commit 见分支 `refactor/0002-storage-v2`（`git log --grep="contracts"`）。
