---
title: Plan 02 — storage：v2 store（records+manifest 读写、恢复规则、路径投影）
description: 实现 SessionStore：typed record 追加/manifest 原子写/恢复规则五分支/隐式分叉/legacy 形状投影（Entries/ActivePath/TreeNodes/RuntimeState/MessagesForContext），正式单测重述 spike 场景。
type: plan
status: pending
created: 2026-07-28T13:35:00Z
---

# Plan 02: storage v2 store

## Context

ADR-0002 操作语义与崩溃一致性规则；spike 分支 `internal/storage/spike_v2_recovery_test.go` 的 `spikeRecover` 为恢复算法原型（4 测试全过）。Plan 01 已交付类型化 Record/Manifest。策略：**SessionStore 对外暴露与 KernelEventLog 相同的 v1 形状接口**（Entries/ActivePath/TreeNodes 返回 `[]map[string]any`，parentId 由行序/注册表合成），使 Plan 03 session 适配最小化且 egress 逐字节兼容（AR-005）。

## Request

新增 `internal/storage/store_v2.go` + `atomic.go` 追加 typed 原语：

- 原语：`AppendRecordFsync(path, contracts.Record)`、`ReadRecordsTearSafe(path) ([]contracts.Record, error)`（撕裂尾容忍/中段 fatal，未知 type 视为损坏）。
- 构造：`NewSessionStore(dir, sessionID, cwd)`（建 records/main.jsonl + manifest）；`OpenSessionStore(dir)`（加载 + 恢复规则 4/5，端口 `Warnings() []string`）。
- 写：`AppendMessage/AppendCompaction/AppendModelChange/AppendModelOptionsChange`（含隐式分叉：HEAD 停历史位时先建分支文件→manifest 注册+HEAD→追加）；`RewindToUserMessage(targetID)` / `Navigate(targetID)`（仅原子写 manifest）；`CreateBranchWithSummary(summary, fromID, details)`（rewind+summarize：分支文件首条 branch_summary → manifest）；`SetName`（manifest.name）。
- 读/投影：`Entries/EntryByID/LeafID/ActivePath/PathToRoot/TreeNodes`（v1 形状，parentId 合成：分支内=前一条，分支首条=parentRecordId，main 首条=nil）；`MessagesForContext(WithHandoff)/LatestCompaction/RuntimeState`（逻辑从 eventlog.go 平移到 typed record）。
- 分支命名：`main` 恒在；新分支 `b<N>`（N=最小未用整数 ≥2）。

## Output Format

代码 + `store_v2_test.go` 单测，覆盖 AC-0001（N-1/N-2/B-1/F-1）、AC-0002（N-1/N-2/N-3/B-1/E-1/E-2 存储层部分）、AC-0003（N-1/N-2/B-1/E-1/F-1/F-2）、AC-0005（N-1/N-2/B-1/E-1/F-1/F-2）、AC-0006-F-1。

## Constraints

- 纯增量：不动 `eventlog.go`/`atomic.go` 既有函数签名（atomic.go 只追加新函数），旧模型并行存活到 Plan 03。
- 双写纪律 AR-003：所有分叉路径固定「分支文件 → manifest」。
- AR-004：消息 append 不写 manifest；HEAD.recordId 恢复规则四分支齐全。
- 不实现 fork（CopyPathTo）与 AppendEntry——Plan 04。

## Checkpoint

`go test ./internal/storage/` 全绿（新旧并存）；`make test` 全仓绿；vet/gofmt 干净。

## Steps

1. atomic.go 追加 typed 原语（TDD 先行）。
2. store_v2.go：构造/恢复 → 写路径（append+隐式分叉、rewind/navigate、CreateBranchWithSummary）→ 投影（legacy 形状、TreeNodes、RuntimeState、MessagesForContext）。分块写文件。
3. store_v2_test.go 按 AC 逐条重述（含 spike 四场景正式化）。
4. 门禁：test/vet/gofmt。
