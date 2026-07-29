---
title: Report 01 — ACP e2e 测试 harness 与 TEST_INFRA 增量检查
description: 增量检查四项结论 + 依据；harness 搭建内容（client/stub/冒烟）；自证证据；遗留说明（旧 harness 由 DEVELOP 替换、真实 --mode acp 联调在 DEVELOP）。
type: report
status: complete
created: 2026-07-29T11:30:00Z
---

# Report 01: ACP e2e 测试 harness 与 TEST_INFRA 增量检查

本轮 DESIGN 增量（迭代 v0.3.0）：BL-0007 ACP 迁移（[ADR-0003](../../adr/0003-acp-protocol.md)，accepted）+ BL-0003 lineage 语义 + BL-0006 诊断收缩（[ADR-0004](../../adr/0004-diagnostics-policy.md)，accepted）。对外协议面整体替换，[interface/0001-acp](../../interface/0001-acp.md) 为首份接口定义。

## 增量检查表

| 检查项 | 结论 | 依据 |
|--------|------|------|
| 既有测试基建 ADR 覆盖本轮需求 | 通过，无需新增 | 本轮无新基建级决策：测试框架（go test）、Mock 方案（httptest 本地替身）、零第三方依赖均沿用 [ADR-0001](../../adr/0001-stack.md)；ACP harness 是框架内组件增量，非 ADR 级选型 |
| 测试框架/Mock 支持新增模块 | 缺口，本容器补齐 | 旧 e2e harness 讲已删除的 rpc 协议；[AC-0003](../../ac/0003-acp-diagnostics.md) AC-0001~0008 多组场景验证方式为 e2e ACP client harness；internal/acp 单测由 colocated go test 覆盖（无需基建）；LLM Mock 沿用既有 fakeModelServer |
| 架构规则文件与契约一致 `[适用]` | N/A | 单 go.mod、单进程 monolith，非多模块/多服务项目（沿用容器 0001 判定；Spec v3 依赖方向 cmd→acp→session→contracts 单向无环，由 code review 保证） |
| CI/门禁仍正常 | 通过 | gofmt/vet/cross-compile 门禁在（v0.2.1 hotfix 加固）；v0.2.1 四个发布工作流全绿（0004 Report）；`make test` 含 e2e 包自动拾取新 harness（本报告自证证据） |

## 搭建内容

| 文件 | 内容 |
|------|------|
| `tests/e2e/acp_harness_test.go` | 帧层（NDJSON，ReadBytes 无 64KB 上限）、RPC 层（call id 配对/notify/反向 request_permission 可编程应答 permHandler）、update 收集器（Updates/UpdateKinds/Chunks(messageId)/ToolCalls()）、WaitUpdate 超时等待、`startRelayACP` 子进程启动器 |
| `tests/e2e/acp_stub_test.go` | in-process stub ACP server：initialize/session/new/prompt（3 chunk 罐装 + end_turn）、慢 prompt（started 握手 chunk + cancel 中断 → cancelled）、request_permission 反向请求、-32601/-32700 |
| `tests/e2e/acp_smoke_test.go` | 5 项冒烟自证（见下） |

同步全部经 id 配对响应与 update 等待，无固定 sleep。spike 经验已吸收：ID 非指针 `json.RawMessage`（`"id":null` 与无 id 可区分）、pending key 用线上字节形式 `string(rawID)`。

## 自证证据（系统测试框架可跑冒烟）

`go test ./tests/e2e/ -run TestSmokeACP -v -count=1`：

- TestSmokeACPInitializeAndSessionNew [PASS]（protocolVersion=1、loadSession capability、sessionId 返回）
- TestSmokeACPPromptChunksAndStopReason [PASS]（3 chunk 共享 messageId 拼出完整文本、stopReason=end_turn）
- TestSmokeACPCancelInterruptsSlowPrompt [PASS]（started 握手后 cancel → stopReason=cancelled）
- TestSmokeACPPermissionRoundTrip [PASS]（反向 request_permission 参数完整、selected 应答回传）
- TestSmokeACPUnknownMethodAndUnknownNotification [PASS]（-32601；未知 notification 忽略后连接可用）

`make test` 全绿（10 包 ok，含 tests/e2e 1.6s）；`go vet ./tests/e2e/` 通过；`gofmt -l tests internal cmd` 无输出。

## 遗留说明

- 旧 `harness_test.go`（rpc 协议）本阶段保留，`make test` 中旧 e2e 仍通过；DEVELOP 实现 `--mode acp` 后由其容器替换旧 harness 与用例。
- harness 对真实 relay `--mode acp` 的首次联调在 DEVELOP（`startRelayACP` 已就位）。
- 付费依赖沙箱验证（真实模型网关）不在本容器，沿用 SYSTEM_TEST 手动一次边界。

## 结论

增量检查完成，唯一缺口（ACP e2e harness）已补齐并自证。**可进入 DEVELOP**。
