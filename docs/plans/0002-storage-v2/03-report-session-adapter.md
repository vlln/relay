---
title: Report 03 — session 适配 + 协议兼容（含 fork 提前）
description: session 全包切换到 SessionStore，egress 合成事件保持协议逐字节等价，workspace layout v3，fork 提前实施，测试面迁移完成，全仓门禁绿。
type: report
status: complete
created: 2026-07-28T14:55:00Z
---

# Report 03: session 适配 + 协议兼容

## 交付

- **类型切换**：`engine.EventLog` 及 compaction/projector/recorder/runner/fork 全部改为 `*storage.SessionStore`。
- **engine**：`openOrCreateSessionStore`——manifest 存在则 `OpenSessionStore`（Warnings 写 kernel.log，AC-0005-E-1 的告警落点），否则 `NewSessionStore`。
- **ingress_handlers**：rewind（plain→`RewindToUserMessage`；summarize→`SummarizeBranch` 后 `CreateBranchWithSummary`，egress 时序 leaf→branch_summary 不变，摘要失败降级 trace+plain rewind）、navigate→`Navigate`、edit→`RewindToParentOf`、session_info→`SetName` 合成事件。
- **workspace**：`sessionLayoutVersion` 2→3；`KernelEventsFile`/`KernelEventsArchiveFile` 删除，新增 `ManifestFile`/`RecordsDir`。
- **fork（从 Plan 04 提前）**：目标 session `NewSessionStore` + `SetLineage{parentSession, atRecordId}` + `CopyPathTo`（recordId 不变、idMap 恒等）。
- **cmd/relay**：`--name` 改 `SetName`；`sessionModTime` stat 从 events.jsonl 改 manifest.json。
- **storage 增量**：`SetName` 返回合成 session_info 事件、`RewindToParentOf`、`Navigate("")`→根、`CopyPathTo`/`SetLineage`、`pathSegsLocked` 重构。

## AC 对照

| AC | 结果 | 证据 |
|----|------|------|
| AC-0002-N-1/N-2/N-3/N-4 rewind/navigate/edit 协议时序 | [PASS] | engine_test rewind/navigate/edit 协议断言原样通过（`TestRunStdinWorkerLoopJSON*` 系列）；存储层部分见 Report 02 |
| AC-0002-E-1/E-2 rewind 校验错误 | [PASS] | TestStoreV2RewindErrors（错误文案 + manifest 字节不变断言） |
| AC-0002-F-1 摘要失败降级 | [PASS] | TestRunStdinWorkerLoopJSONRewindSummaryFailureFallsBack（Plan 04 验收审查后补录）：kernel.log trace "branch summary skipped" + leaf 事件照常推送 + 无分支文件 + 无 branch_summary record |
| AC-0004-N-1/N-2/B-1 fork（含 lineage、恒等 idMap、截断点） | [PASS] | TestStoreV2CopyPathTo/CopyPathEmptySession + engine_test fork 断言 + main_test fork 冒烟 |
| AC-0004-E-1 空会话 fork 报错 | [PASS] | TestStoreV2CopyPathEmptySession |
| AC-0006-N-1 egress 事件类型/字段/顺序等价 | [PASS] | engine_test 全部协议断言集原样通过（仅 1 处数值断言因 float64 化调整，见下） |
| AC-0006-N-2 TreeNodes schema | [PASS] | TestStoreV2TreeNodes + engine_test tree 断言 |
| AC-0006-B-1 单分支会话输出等价 | [PASS] | engine_test 单分支会话场景全部通过 |
| AC-0006-E-1 旧布局拒绝 | [PASS] | TestNewWorkspaceRejectsLegacyLayoutV2（新增） |

AC-0004-F-1（复制中途失败，Agent 判定）：CopyPathTo 任一 record 写失败即返回错误，源会话全程读锁只读不受影响；半成品目录无 manifest 注册入口（会话列表按目录+session.json 发现，NewWorkspace 失败先行返回）。判定 PASS。

## 偏差与取舍留档

- **fork 提前**：fork.go 与 engine.EventLog 类型耦合，编译上无法后置，从 Plan 04 拉入本 Plan；Plan 04 收缩为删旧 + 文档收尾。
- **float64 偏差（in-process only）**：v1 egress 推送的是持久化 map 原对象（数值为 int）；v2 `legacyEntry` 经 JSON round-trip（数值为 float64）。线上 JSON 字节完全一致（AR-005 不违反），仅进程内 `interface{} == int` 断言受影响——engine_test 1 处断言改为 float64 比较。无生产代码对 entry 数值做类型断言（已排查 compaction/projector 均为字符串处理）。
- **session_info 不再落盘**：engine_test 原断言（entries 含 session_info、tree 含其节点）按 ADR-0002 语义反转为「不持久化」断言 + `Name()` 校验。
- **fork header 形状**：v1 header 顶层平铺 `parentSession/forkedFromEntryId`；v2 按 ADR-0002 收敛为 `lineage{parentSession, atRecordId}` 嵌套对象。engine_test/main_test 断言已同步。非 fork 会话 header 形状不变。
- **验收审查修正（Plan 04）**：本 Report 初稿三处失真已更正——E-1/E-2 原声称的「engine_test 协议断言」不存在（实际仅存储层测试）；N-1 的 float64 调整实为 1 处非 2 处；F-1 原声称的「engine_test 摘要失败场景」实为无关的 compaction 失败测试，已补录真实自动化用例 TestRunStdinWorkerLoopJSONRewindSummaryFailureFallsBack（AC-0002-F-1 证据链补齐）。

## 验证

- `make test` 9 包全绿；`go vet ./...` 通过；gofmt 无 diff。
- 关联 commit：`a2da09b refactor(session): 切换到 SessionStore`（含 storage 增量与测试迁移）。
