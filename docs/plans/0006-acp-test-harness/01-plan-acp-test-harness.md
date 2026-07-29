---
title: Plan 01 — ACP e2e 测试 harness
description: TEST_INFRA 增量搭建：为 tests/e2e 建立 ACP v1 client harness（帧层/RPC 层/事件收集/同步原语/反向请求应答），以 in-process stub server 冒烟自证；不含业务测试用例（属 DEVELOP）。
type: plan
status: done
created: 2026-07-29T11:00:00Z
---

# Plan 01: ACP e2e 测试 harness

## 目标

旧 e2e harness（`tests/e2e/harness_test.go`）讲已删除的 rpc 协议，而 [AC-0003](../../ac/0003-acp-diagnostics.md) 多个场景的验证方式为「e2e ACP client harness」。本 Plan 搭建该 harness（武器工厂），业务用例由 DEVELOP 各 Plan 编写。旧 harness 本阶段保留不动，DEVELOP 替换。

## Constraints

- 零第三方依赖；不改 `tests/e2e/` 之外的生产代码；不改权威文档
- 线协议以 [interface/0001-acp](../../interface/0001-acp.md)（active）为唯一权威
- 同步只用 id 配对响应与 update 等待，禁止固定 sleep
- 复用 spike 经验：ReadBytes 读帧（无 64KB 上限）、ID 非指针 RawMessage、pending key 用 `string(rawID)`、notification 无 id

## 步骤

1. `tests/e2e/acp_harness_test.go`：帧层（NDJSON 读写）+ RPC 层（call/notify/反向 session/request_permission 可编程应答）+ update 收集器（Updates/UpdateKinds/Chunks/ToolCalls）+ WaitUpdate 超时等待 + `startRelayACP` 子进程启动器（供 DEVELOP 联调真实 `--mode acp`）
2. `tests/e2e/acp_stub_test.go`：in-process stub ACP server（initialize/session/new/prompt 罐装 chunk、慢 prompt 可被 cancel、request_permission 反向请求、-32601/-32700）
3. `tests/e2e/acp_smoke_test.go`：5 项冒烟自证（initialize+session/new、prompt chunk 流+stopReason、cancel 中断慢 prompt、permission 往返、未知方法 -32601 + 未知 notification 忽略）
4. 自证：`go test ./tests/e2e/ -run TestSmokeACP -v` 全绿 + `make test` 全绿 + vet/gofmt 干净
5. 增量检查结论写入 01-report

## Checkpoint

- [ ] 5 项 SmokeACP 测试 PASS
- [ ] `make test` 全绿（10 包）
- [ ] gofmt/vet 干净
- [ ] 01-report 含增量检查表（检查项 | 结论 | 依据）与自证证据
