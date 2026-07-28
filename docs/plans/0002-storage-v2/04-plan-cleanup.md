---
title: Plan 04 — 收尾（删旧 eventlog、Spec 现状翻转、CHANGELOG）
description: 删除 v1 KernelEventLog 与 eventlog 测试，共享助手迁至 legacy_shape.go；行为测试移植到 store_v2_test.go；Spec 0001 现状翻转（version 1→2）；CHANGELOG Unreleased 条目。
type: plan
status: done
created: 2026-07-28T15:20:00Z
---

# Plan 04: 收尾

## Context

Plan 03 将 fork 提前实施，本 Plan 收缩为删旧 + 文档收尾。session 全包已走 SessionStore，`internal/storage/eventlog.go`（v1 KernelEventLog）已无生产消费点，仅剩 eventlog 专属测试与跨文件共享助手需要处置。Spec 0001 在 DESIGN 阶段写的是「存储模型 v2（planned）」目标模型小节，实施完成后需翻转为现状描述。

## Request

1. 删除 `internal/storage/eventlog.go` + `eventlog_test.go`；跨文件共享助手（previewEntry/metadataEntry/isUserAuthoredTextMessage/latestCompaction/handoffTemplateForCompaction/mergeModelOptions 等）迁至 `internal/storage/legacy_shape.go`。
2. 行为测试移植到 `store_v2_test.go`：compaction 投影、handoff 模板、branch context、TreeNodes schema/rewindable 过滤/rewind 分支分组（v2 预期：无 leaf 节点行）、RuntimeState 合并；`TestTreeNodesUsesStableSchema` 保留同名（AC-0006-N-2 引用）；v1 CopyPathTo 测试由 v2 等价测试取代。
3. Spec 0001 现状翻转：frontmatter version 1→2；「存储模型 v2（planned）」小节替换为现状描述（records/\<branch\>.jsonl + manifest.json 两节）；模块表、会话目录表、BR-001..005/009、术语表同步改写；04a 标注 superseded 的指引保留。
4. CHANGELOG 顶部加 Unreleased 条目（存储 v2 迁移 + CI 修复）。

## Output Format

代码 + 文档改动分开 commit；全仓门禁绿。

## Constraints

- 共享助手迁移不改变任何行为，仅搬位置。
- Spec 中 v1 events.jsonl 仅保留两处有意留档（26 行 04a superseded、69 行现状引言的"v1 已作废"）。
- 代码里 `events.jsonl` 残留仅允许出现在旧布局拒绝测试（AC-0006-E-1）。

## Checkpoint

`make test` 全仓绿；`go vet ./...` 通过；gofmt 无 diff；`grep -rn 'events.jsonl' internal/ cmd/` 仅剩 AC-0006-E-1 测试两处。

## Steps

1. 助手迁移 legacy_shape.go，删 eventlog.go/eventlog_test.go。
2. 行为测试移植，全仓门禁。
3. Spec 翻转 + CHANGELOG，docs commit。
