---
title: Plan 01 — TEST_INFRA 增量检查（BL-0001）
description: 对照本轮 DESIGN 增量（ADR-0002 存储 v2）检查既有测试基建，修复发现的 CI/文档漂移，结论留档供 DEVELOP 准入。
type: plan
status: done
created: 2026-07-28T12:45:00Z
---

# Plan 01: TEST_INFRA 增量检查

关联：BL-0001、[ADR-0002](../../adr/0002-storage-multibranch.md)。方法依据：devloop phase-test-infra「增量检查」（非首次迭代不重复搭建，只补缺口）。

## 步骤

1. 对照增量检查表逐项核对：基建 ADR 覆盖、测试框架/Mock 支持、架构规则适用性、CI/门禁状态。
2. 跑基线 `make test` + `make vet` + `gofmt -l`，确认本地门禁状态。
3. 修复发现的缺口（CI 漂移、格式漂移、文档索引漂移）。
4. 填写 CONTRIBUTING §六 测试段占位。
5. 结论 + 依据 + 证据路径写入 01-report。

## 边界

- 不编写业务测试用例（DEVELOP 职责），不修改 Spec/业务 ADR。
- 不重复搭建既有基建（go test、Makefile、CI、容器验证链路已就绪）。
