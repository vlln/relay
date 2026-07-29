## 执行容器：0002-storage-v2

DEVELOP 阶段，BL-0001 会话存储模型 v2 实施。依据：[ADR-0002](../../adr/0002-storage-multibranch.md)（accepted）、[AC-0002](../../ac/0002-session-storage-v2.md)（active）。分支：`refactor/0002-storage-v2`（单一分支承载全部执行单元，最后一次 merge 回 develop）。

## 子任务状态表

| 编号 | 任务 | Plan | Report | 状态 |
|------|------|------|--------|------|
| 01 | contracts：record/manifest 类型化 struct | [01-plan](01-plan-contracts-records.md) | [01-report](01-report-contracts-records.md) | done |
| 02 | storage：v2 store（records+manifest 读写、恢复规则、路径投影） | [02-plan](02-plan-storage-store.md) | [02-report](02-report-storage-store.md) | done |
| 03 | session 适配：egress 合成事件、engine/recorder/projector/compaction、workspace v3、cmd/relay、fork（提前） | [03-plan](03-plan-session-adapter.md) | [03-report](03-report-session-adapter.md) | done |
| 04 | 收尾：旧 eventlog 删除、Spec 现状翻转、CHANGELOG | [04-plan](04-plan-cleanup.md) | [04-report](04-report-cleanup.md) | done |

## 共享汇聚点声明

- `internal/contracts/types.go`：01 新增 record 类型，03 删除旧 event type 常量。
- `internal/session/engine_test.go`（95KB 协议断言集）：03 迁移主力，AC-0006-N-1/N-2 复用其断言。
- 单容器单分支，无并行容器，无跨容器冲突面。

## 验收对照

逐条对照 AC-0002 六个 AC 组（record 纯净度 / rewind·navigate·edit / 隐式分叉 / fork / 模型状态折叠 / egress 协议兼容）。spike 已验证场景（崩溃恢复类）在 02 以正式单测重述。

## 验收审查结论（Plan 04 收尾时执行）

24 条 AC 全量核对四份 Report → 测试存在性 grep → 每 AC 组抽查 ≥2 个测试全文断言 → `go test` 实跑 → commit 反向定位（`git log --grep="AC-"`：b81ac9d / 7af80a4 / a2da09b / 06400a8 均标注 AC 编号且 diff 含声称测试）。

- 24 条 AC 证据真实、断言实质、测试真绿；AC-0004-F-1 为约定的 Agent 判定（Report 03 有文字论证）。
- 审查发现 AC-0002-F-1 原证据链断裂（Report 03 误引 compaction 失败测试），已补录自动化用例 `TestRunStdinWorkerLoopJSONRewindSummaryFailureFallsBack`，并修正 Report 03 三处失真描述（见该 Report 偏差留档末节）。
- 无本次重构引入的静默跳过；engine_test 预存 3 处 `t.Skip` 由 50eeae0（本分支工作开始前）引入，与本容器无关。

结论：**验收通过，可合并。**
