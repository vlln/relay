---
title: Plan 01 — ACP client harness（e2e 测试基建）
description: 在 tests/e2e 新增 ACP client harness（NDJSON 帧层 / RPC 层 / 反向请求应答 / session-update 事件收集 / 超时等待原语 + relay --mode acp 进程管理），以测试内 stub ACP server 冒烟自证各层机制；不写业务测试用例。
type: plan
status: pending
created: 2026-07-29T11:57:31Z
---

# Plan 01: ACP client harness + 冒烟自证

## Context

迭代 v0.3.0（BL-0007 ACP 迁移）契约已冻结：[interface/0001-acp](../../interface/0001-acp.md)（active）定义 ACP v1 wire 协议全文，[AC-0003](../../ac/0003-acp-diagnostics.md) 多个场景的验证方式为「e2e ACP client harness」。现有 `tests/e2e/harness_test.go` 是旧 rpc 协议 harness（DEVELOP 阶段才替换），ACP harness 为新增文件，不动旧文件。spike/acp-stdlib-server 已验证帧解析、id 配对、判别规则，经验直接沿用。

## Request

1. `tests/e2e/acp_harness_test.go` 新增测试用 ACP client：
   - 进程管理：启动 `relay --mode acp` 子进程（binary 由 TestMain 构建，沿用现有 harness 做法），stdin/stdout 接管（`--mode acp` 本迭代 DEVELOP 才实现，此路径仅提供不冒烟）。
   - 帧层：NDJSON 读写（bufio.Reader.ReadBytes，大帧安全）；request/notification/response 三分支判别（method 非空+有 id=request；method 非空+无 id=notification；无 method+有 id=response）；id 生成与 echo（非指针 json.RawMessage，pending 配对 key=string(rawID)）。
   - RPC 层：Call(method, params) → result/error（id 配对 + 超时）；Notify(method, params)；反向请求处理：`session/request_permission` 可编程应答 selected（四种 optionId）/cancelled。
   - 事件收集：session/update 收集器——按 messageId 分组 chunk、按 toolCallId 跟踪状态序列、重放模式收集完整历史；断言友好查询 API（Updates() / Chunks(messageId) / ToolCalls() / UpdateKinds()）。
   - 同步助手：等待特定 update/notification 的超时等待原语（替代旧 harness 的 ready 同步）。
2. 冒烟自证（测试内 in-process stub ACP server，io.Pipe 对接）：initialize/session/new/prompt 罐装响应 + request_permission 反向请求 + cancel 中断慢 prompt + load 重放收集 + 大帧 + 错误码（-32601/-32700）。测试命名带 Smoke 前缀。
3. Report 含 TEST_INFRA 增量检查结论（四检查项表格）+ 自证证据 + 遗留说明。

## Output Format

`tests/e2e/acp_harness_test.go` 全绿（Smoke 测试）；docs/plans/0006-acp-test-harness/01-report-acp-test-harness.md（status complete）。

## Constraints

- 零第三方依赖（ADR-0001）；不改 tests/e2e 之外的生产代码；不改 docs/adr、docs/spec、docs/ac、docs/interface。
- 旧 harness_test.go / e2e_test.go 保留不动；harness 只搭建基建，不写业务测试用例（DEVELOP 职责）。
- 文档与代码分开 commit；commit 格式 `<type>(<scope>):`（代码 test(e2e)，文档 docs(plan)）。

## Checkpoint

`go test ./tests/e2e/ -count=1 -run Smoke -v` 全绿；`make test` 全仓绿；`make vet`、`gofmt -l tests cmd internal` 干净。

## Steps

1. 执行容器文档（README + plan + report 骨架）。
2. acpClient：帧层 + RPC 层 + 反向请求应答 + 事件收集器 + 等待原语 + 进程管理。
3. stubACPServer（in-process）+ Smoke 测试逐个跑绿。
4. 全量验证 + Report 回填 + 状态翻转。
