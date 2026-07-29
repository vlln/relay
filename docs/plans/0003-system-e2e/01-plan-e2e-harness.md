---
title: Plan 01 — 黑盒 e2e 基建 + AC-0002 六组场景执行
description: 新建 tests/e2e 包：go build 二进制 + httptest 假模型服务（openai-responses SSE）+ 临时 RELAY_HOME + rpc 模式 JSONL 驱动；按 AC-0002 六组执行黑盒场景（record 纯净度、rewind/navigate/edit、隐式分叉、fork、configure/崩溃恢复、协议兼容/旧布局拒绝）；产出测试报告。
type: plan
status: pending
created: 2026-07-29T04:41:00Z
---

# Plan 01: 黑盒 e2e 基建 + 场景执行

## Context

单元与开发集成自测已在 DEVELOP 门禁完成（9 包绿）。SYSTEM_TEST 需要完整成品黑盒验证：cmd/relay 现有 main_test 全是进程内测试，无二进制级 e2e。scripts/quickstart.sh 已证明黑盒模式可行（临时 RELAY_HOME + python 假模型 + registry + print 模式），本 Plan 将其固化为 Go 测试基建并扩展到 rpc 模式全场景。

## Request

1. `tests/e2e/` 新包（`go test ./tests/e2e/` 可独立运行，纳入 `go test ./...`）：TestMain 构建 relay 二进制一次；helper 提供临时 RELAY_HOME（复制 agents/base + 写 registry.json 指向 httptest openai-responses stub）、rpc 进程驱动（stdin 写 ingress JSON、stdout 读 egress JSON 帧，以 `ready`/`error` 帧按 ingress id 同步）。
2. 黑盒场景（每场景一个 Test，断言 egress 帧序列 + 文件系统状态）：
   - AC-0001：prompt 回合后 records/main.jsonl 存在；逐行断言 record JSON 键 ⊆ 白名单且无 parentId/targetId/name；manifest.json HEAD.branch=main、recordId 为 null。
   - AC-0002：两个 prompt 回合后 rewind（plain）→ egress leaf 且 records 文件字节不变（仅 manifest 重写）；navigate → leaf；edit → egress edit 含原内容。
   - AC-0003：rewind 后新 prompt → records/ 出现第二分支文件、manifest.branches 注册 {parentBranch, parentRecordId}；tree 帧含分支结构。
   - AC-0004：fork ingress → egress fork 含恒等 idMap；新会话目录 records/main.jsonl 内容 = 源 active path（recordId 不变）；manifest.lineage 正确；源会话文件不变。
   - AC-0005：configure → model_change record 落盘；进程退出后以 --session 重开 → ready + history 完整（黑盒崩溃恢复/持久性）。
   - AC-0006：事件类型/字段/顺序断言（leaf/tree/history_batch 帧形状）；手工构造 layout version 2 会话（session.json + events.jsonl）以 --session 打开 → 报 "unsupported session layout version"。
3. 失败时按判定表分类（基建缺陷/设计缺陷/局部 bug），局部 bug 走 fix/* 分支。
4. Report 产出：测试摘要表（层/通过数/失败用例/耗时）+ AC 对照 + 失败分类结论。

## Output Format

`tests/e2e/e2e_test.go`（+ 必要 helper 文件）全绿；docs/plans/0003-system-e2e/01-report-e2e.md。

## Constraints

- 不新增功能代码、不改 Spec/ADR；测试基建-only 分支。
- 假模型服务只替代外部付费 LLM 依赖（TEST_INFRA 约定），不替代被测系统任何部分。
- 测试须 hermetic：无真实网络、无真实凭证、可并发安全（t.TempDir + 动态端口）。

## Checkpoint

`go test ./tests/e2e/ -count=1 -v` 全绿；`make test` 全仓绿（含新包）；vet/gofmt 干净。

## Steps

1. 基建：TestMain 构建 + env/stub/rpc helper，单个冒烟 Test 跑通。
2. 六组场景逐个实现并跑绿。
3. 失败分类（如有）+ 修复循环。
4. Report + 容器 README 状态更新。
