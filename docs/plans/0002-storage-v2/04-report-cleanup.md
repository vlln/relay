---
title: Report 04 — 收尾（删旧 eventlog、Spec 现状翻转、CHANGELOG）
description: v1 KernelEventLog 与其测试删除，共享助手迁 legacy_shape.go，行为测试移植 store_v2_test.go 全绿；Spec 0001 现状翻转（version 2），CHANGELOG Unreleased 条目；全仓门禁绿。
type: report
status: complete
created: 2026-07-28T15:35:00Z
---

# Report 04: 收尾

## 交付

- **删旧**：`internal/storage/eventlog.go` + `eventlog_test.go` 删除（v1 KernelEventLog 全数移除）。
- **助手迁移**：previewEntry/metadataEntry/isUserAuthoredTextMessage/isEmptyAbortedAssistantMessage/latestCompaction/handoffTemplateForCompaction/jsonString/marshalContent/mergeModelOptions 迁至新文件 `internal/storage/legacy_shape.go`，行为不变。
- **测试移植**（store_v2_test.go，全绿）：TestStoreV2MessagesForContextAppliesLatestCompaction、…UsesPersistedCompactionHandoffTemplate、TestStoreV2BranchContextUsesActivePath、TestTreeNodesUsesStableSchema（AC-0006-N-2 引用名保留）、TestTreeNodesOnlyUserAuthoredTextIsRewindable、TestStoreV2TreeNodesMatchesRewindBranches（v2 预期：无 leaf 节点行、navigate 到末尾+append 不分叉留在 main、分支按注册序分组）、TestStoreV2RuntimeStateMergesOptionsOnActivePath；v1 CopyPathTo 测试由 TestStoreV2CopyPathTo（v2 recordId 不变语义）取代；`equalStringSlices` 补齐。
- **Spec 0001 现状翻转**：frontmatter version 1→2；「存储模型 v2（planned）」目标小节删除，替换为现状的 `### records/\<branch\>.jsonl` 与 `### manifest.json` 两节（5 种 record type 表、HEAD.recordId 三态、操作语义）；模块表「事件轨迹存储」行、会话目录表（manifest.json + records/ 两行）、BR-001/002/003/004/005/009、术语表（Records/HEAD/Active Path/Branch）全部改写为 v2 语义；04a 在 26 行标注 superseded；v1 events.jsonl 仅保留两处有意留档。
- **CHANGELOG**：Unreleased 条目——存储模型 v2 迁移（records+manifest、record 类型化、layout version 3、旧会话作废、fork recordId 不变）、provider-gateway 移除、CI 修复（gofmt 门禁、develop 触发）。

## AC 对照

| AC | 结果 | 证据 |
|----|------|------|
| AC-0001-N-1/N-2 record 纯净度（无操作/指针混入） | [PASS] | eventlog 删除后 records/ 仅剩 5 种数据 record；TestStoreV2* 系列断言文件内容 |
| AC-0003-N-1 隐式分叉分支注册 | [PASS] | TestStoreV2TreeNodesMatchesRewindBranches（分支按注册序分组、末尾 append 不分叉） |
| AC-0006-N-2 TreeNodes schema 稳定 | [PASS] | TestTreeNodesUsesStableSchema 原样保留通过 |
| AC-0006-E-1 旧布局拒绝 | [PASS] | workspace_test 保留 events.jsonl 构造的拒绝用例（代码中仅剩的 events.jsonl 引用） |

## 偏差与取舍留档

- Spec 翻转以 python 切块初稿出现残段（孤立半表），已用精确文本 Edit 修复；最终 `git diff docs/spec` 目检通过（30 insertions / 50 deletions）。
- legacy_shape.go 初稿误引入 relaycompaction import 与 `var _ =` 占位，编译前已移除。

## 验证

- `make test` 9 包全绿；`go vet ./...` 通过；gofmt 无 diff（删 eventlog + 移植测试后终跑）。
- `grep -rn 'events.jsonl' internal/ cmd/` 仅剩 workspace_test.go AC-0006-E-1 用例两处（注释 + 构造文件名），符合约束。
- 关联 commit：`16b5eb0 refactor(storage): 删除 v1 KernelEventLog`；docs 改动随本 Report 一并提交。
