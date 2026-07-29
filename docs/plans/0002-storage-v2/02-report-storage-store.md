---
title: Report 02 — storage v2 store（records+manifest 读写、恢复规则、路径投影）
description: SessionStore 落地：typed record 追加/隐式分叉/manifest-only HEAD 移动/恢复规则五分支/legacy 形状投影，24 个新单测全绿，AC-0001/0002/0003/0005/0006-F-1 存储层场景闭环。
type: report
status: complete
created: 2026-07-28T14:05:00Z
---

# Report 02: storage v2 store

## 交付

- `internal/storage/atomic.go`（追加）：`AppendRecordFsync`（写前 Validate 白名单）、`ReadRecordsTearSafe`（撕裂尾丢弃/中段 fatal 带行号/未知 type fatal）。
- `internal/storage/store_v2.go`：`SessionStore`——`NewSessionStore`/`OpenSessionStore`（恢复规则 4/5 + `Warnings()`）、`AppendMessage/AppendCompaction/AppendModelChange/AppendModelOptionsChange`（隐式分叉内建）、`RewindToUserMessage`/`Navigate`（manifest-only，返回合成 leaf 事件）、`CreateBranchWithSummary`（分支文件→manifest 固定写序）、`SetName`、`Entries/EntryByID/LeafID/ActivePath/PathToRoot/TreeNodes/MessagesForContext(WithHandoff)/LatestCompaction/RuntimeState`（v1 形状投影，parentId 由行序+注册表合成）。
- `internal/storage/store_v2_test.go`：24 个测试（4 个 typed IO 原语 + 20 个 store 场景）。

## AC 对照

| AC | 结果 | 证据（测试名） |
|----|------|------|
| AC-0001-N-1 追加写 main+fsync，manifest 不变 | [PASS] | TestStoreV2CreateAndAppend（manifest 字节比对 + raw 行字段白名单） |
| AC-0001-N-2 type 集合 + 禁用字段 | [PASS] | TestStoreV2RecordPurityAcrossTypes |
| AC-0001-B-1 注册空分支首行追加 | [PASS] | TestStoreV2AppendToRegisteredEmptyBranch |
| AC-0001-E-1 未知 type 拒绝 | [PASS] | TestRecordIOUnknownTypeFatal + contracts TestRecordValidateTypes |
| AC-0001-F-1 重开持久性 | [PASS] | TestStoreV2ReopenDurability |
| AC-0002-N-1/N-3 rewind/navigate 仅写 manifest + 合成 leaf | [PASS] | TestStoreV2RewindManifestOnly / TestStoreV2Navigate（records 字节比对） |
| AC-0002-N-2 rewind+summarize 写序与注册 | [PASS] | TestStoreV2CreateBranchWithSummary（egress 时序部分归 Plan 03） |
| AC-0002-B-1 分支起点哨兵 | [PASS] | TestStoreV2RewindToFirstMessage（HEAD `{main,""}`，投影为空） |
| AC-0002-E-1/E-2 目标不存在/不可 rewind | [PASS] | TestStoreV2RewindErrors（manifest 不变） |
| AC-0003-N-1 隐式分叉写序 | [PASS] | TestStoreV2ImplicitFork（main 不变 + 跨分叉点 active path + parentId 合成） |
| AC-0003-N-2 TreeNodes 注册表派生 | [PASS] | TestStoreV2TreeNodes（schema 键 + 双子树 + active 标记 + rewindable） |
| AC-0003-B-1 空分支回退分叉点 | [PASS] | TestStoreV2EmptyBranchRecovery |
| AC-0003-E-1/F-1 孤儿文件忽略 | [PASS] | TestStoreV2OrphanBranchFileIgnored（HEAD 不劫持 + warning + 可继续写） |
| AC-0003-F-2 HEAD 分支文件缺失 | [PASS] | TestStoreV2HeadBranchFileMissing（报错列已注册分支） |
| AC-0005-N-1/N-2 跨分支折叠/rewind 排除 | [PASS] | TestStoreV2RuntimeStateAcrossBranches |
| AC-0005-B-1 recordId null 取末行 | [PASS] | TestStoreV2HeadNullTakesTail |
| AC-0005-E-1 recordId 找不到截断+告警 | [PASS] | TestStoreV2HeadRecordNotFound |
| AC-0005-F-1/F-2 撕裂尾/中段损坏 | [PASS] | TestRecordIOTornTailDiscarded / TestRecordIOMidCorruptionFatal |
| AC-0006-F-1 manifest 损坏 | [PASS] | TestStoreV2ManifestCorrupted（records 不改动） |

spike 四场景已全部以正式单测重述（ orphan / torn / HEAD 五分支 / durability ）。

## 设计取舍留档

- **v1 形状投影层**：SessionStore 对外读面与 KernelEventLog 同形（`legacyEntry` 由 record marshal→map 并注入合成 parentId），preview/metadata/isUserAuthoredTextMessage 等 map 助手直接复用——Plan 03 的 session 适配面最小化，AR-005 逐字节兼容靠此层保证。
- **分支命名** `b<N>`（N=最小未用 ≥2）：ADR 留给实现；确定性、`ls records/` 可读。
- **恢复 normalize**：recordId 找不到时仅在内存 normalize 为 nil（尾），不改写磁盘 manifest——恢复幂等，重写与否对外不可见。
- **rewind 到分支首条 record**：HEAD 规范化为分叉点 `{parentBranch, parentRecordId}`，而非 `{branch,""}`；`""` 哨兵只出现在「rewind 到 main 首条」。
- 修复一处测试预期错误（非实现错误）：rewind+summarize 后上下文为 4 条（u1/a1/summary/u3），初版断言误写 3。

## 验证

- `go test ./internal/storage/` 全绿（新旧并存）；全仓 `make test` 9 包绿；vet/gofmt 干净。

## 关联 Commit

- `git log --grep="storage" refactor/0002-storage-v2`（atomic typed 原语 + store_v2 + 测试）。
