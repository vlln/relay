## 执行容器：0007-acp-migration

DEVELOP 主容器（迭代 v0.3.0）：BL-0007 ACP 迁移 + BL-0003 fork lineage 语义修正 + BL-0006 诊断日志收缩。分支：`feat/0007-acp-migration`（从 develop 拉出，合并回 develop）。

契约依据：Spec v3（BR-011/BR-012）、ADR-0003（ACP 协议）、ADR-0004（诊断政策）、AC-0003、interface-0001（字段级权威）。生产实现以 spike/acp-stdlib-server 原型为参照。

## 子任务状态表

| 编号 | 任务 | Plan | Report | 状态 |
|------|------|------|--------|------|
| 01 | internal/acp 生产包 + `--mode acp` CLI 接线 + initialize/session/new/session/load | [01-plan](01-plan-acp-core.md) | [01-report](01-report-acp-core.md) | in_progress |
| 02 | session/prompt turn 桥接 + cancel + set_config_option | [02-plan](02-plan-prompt-bridge.md) | [02-report](02-report-prompt-bridge.md) | pending |
| 03 | `_relay/*` 扩展方法 + `_relay/compaction` + permission 桥接 | [03-plan](03-plan-relay-extensions.md) | [03-report](03-report-relay-extensions.md) | pending |
| 04 | BL-0003 lineage 写 session id + BL-0006 诊断收缩代码删除 | [04-plan](04-plan-lineage-diagnostics.md) | [04-report](04-report-lineage-diagnostics.md) | pending |
| 05 | 旧协议移除 + e2e 用例重写 + 设计文档标 superseded | [05-plan](05-plan-legacy-removal.md) | [05-report](05-report-legacy-removal.md) | pending |
