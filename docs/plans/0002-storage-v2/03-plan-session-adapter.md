---
title: Plan 03 — session 适配 + 协议兼容（含 fork 提前）
description: engine/session 全包切换到 SessionStore；ingress handlers 改走合成事件（rewind/navigate/edit/session_info）；workspace layout version 2→3；cmd/relay 适配；fork 因类型耦合提前实施；测试面迁移。
type: plan
status: pending
created: 2026-07-28T14:20:00Z
---

# Plan 03: session 适配 + 协议兼容

## Context

Plan 02 交付的 SessionStore 对外暴露 v1 形状读面（AR-005 兼容层）。session 包全部消费点已盘点：engine（创建/重开）、ingress_handlers（rewind/navigate/edit/configure/session_info/tree/history）、compaction、projector、recorder、runner、fork、workspace（layout version）、cmd/relay（AppendSessionInfo、stat）。**fork.go 与 engine.EventLog 类型耦合，类型切换必然同时触碰 fork——fork 实施从 Plan 04 提前到本 Plan**（Plan 04 收缩为删旧+文档收尾）。

## Request

1. storage 增量（store_v2.go）：`SetName` 返回合成 session_info 事件；`RewindToParentOf(targetID)`（edit 路径，仅 role 校验由 handler 做）；`Navigate("")` 映射到 `{main,""}`；`CopyPathTo(target, targetID)`（recordId 不变、idMap 恒等、active path 复制到 target main）+ `SetLineage`；`pathSegsLocked` 重构路径行走。
2. workspace：`sessionLayoutVersion` 2→3；删除 `KernelEventsFile` 字段与 `KernelEventsArchiveFile`（若无用）。
3. engine：`EventLog *storage.SessionStore`；manifest 存在 → `OpenSessionStore`（Warnings 写 kernel.log），否则 `NewSessionStore`。
4. ingress_handlers：rewind（plain → RewindToUserMessage；summarize → SummarizeBranch 后 CreateBranchWithSummary，egress 时序 leaf→branch_summary 不变，失败降级 trace+plain rewind）；navigate → Navigate；edit → EntryByID 校验 + RewindToParentOf；session_info → SetName 合成事件推送。
5. compaction/projector/recorder/runner/fork 类型切换；fork 写 lineage `{parentSession, atRecordId}`。
6. cmd/relay：`AppendSessionInfo` → `SetName`；会话列表 stat 从 events.jsonl 改为 records/。
7. 测试迁移：engine_test/projector_test/workspace_test/main_test 的 v1 构造与 SetLeaf 调用改为 v2 API。

## Output Format

代码 + 迁移后的测试全绿。AC-0002（N-1..N-4、E-1/E-2、F-1 协议时序）、AC-0004（fork 全部）、AC-0006（N-1/N-2/B-1/E-1）由 engine_test 协议断言与新单测覆盖。

## Constraints

- egress 事件形状与时序逐字节等价（AR-005）：合成 leaf/session_info 事件的字段集与 v1 落盘版一致。
- 不删除 eventlog.go 与 events.jsonl 相关常量（Plan 04 收尾）。
- 旧布局（version 2）打开报 "unsupported session layout version"，不做迁移（AC-0006-E-1）。

## Checkpoint

`make test` 全仓绿；vet/gofmt 干净；engine_test 协议断言集原样通过（事件序列不变）。

## Steps

1. storage 增量 API + 单测。
2. workspace/engine/类型切换，编译打通。
3. ingress_handlers 重接线。
4. fork 重写 + cmd/relay。
5. 测试迁移，全仓门禁。
