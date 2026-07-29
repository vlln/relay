---
title: ADR-0004 内核诊断数据政策
description: 内核诊断写入收缩：删除 tool/MCP 调用日志（与 records 重复），模型原始流改 opt-in（RELAY_KERNEL_DEBUG），private/ 路径收敛，诊断区脱离布局版本门禁。
type: adr
status: accepted
created: 2026-07-29T08:00:00Z
---

# ADR-0004: 内核诊断数据政策 —— records 唯一事实源，调试脚手架 opt-in

关联 backlog：BL-0006。关联 Spec：[0001-relay](../spec/0001-relay.md)（BR-012、会话目录表）。关联 ADR：[ADR-0002](0002-storage-multibranch.md)（存储模型 v2，records 纯数据唯一事实源的延续）。

---

## 背景

存储模型 v2（ADR-0002）落地后，`records/` 已是会话交互数据的纯数据唯一事实源：模型/工具/hook 的失败均作为带错误标记的事件落入 records（BR-010）。但内核仍 always-on 写三类诊断文件：

1. **tool/MCP 的调用日志**：`private/<component>/{tools,mcps}/<name>/kernel/` 下的 `stream.jsonl`（原始 IPC 帧，每帧一次追加）与 `history.jsonl`（call/result/error 摘要）。history 与 records 的 `tool_use`/`tool_result` 块重复；协议违规与失败已由 BR-010 兜底入 records。
2. **模型原始流**：`kernel/model-stream.jsonl`（原始模型流式输出）与 `kernel/model.err.log`，每会话常驻写入。

这些文件全部只写不读——全代码库无任何消费方。stream.jsonl 更是每个流式 IPC 帧触发一次磁盘写，成本持续发生而收益为零。

harness-adapter 项目对九家 harness 的调研提供了参照：8/9 不持久化原始模型流（唯一例外 Grok，且其存的是逻辑 chunk 而非 SSE 帧）；调试普遍走 opt-in 开关 + 独立诊断渠道（如 Claude Code 的 `--debug` 模式）。但 relay 与这些 harness 有一处本质差异：relay 是**源系统**本身，模型流丢掉的原始字节没有上游可兜底重取——这是保留开关而非全删的理由。

另一处结构性问题：`private/<component>/` 的 component 维度存在 `_unknown` 兜底值，证明该维度在填充时不可靠（信息不可得时硬编一层目录），属推测性通用设计。

---

## 决策内容

### 删除 tool/MCP 调用日志

删除 `stream.jsonl` 与 `history.jsonl` 的写入：包括 workspace 对应 helper、runtime 相关字段、全部 Append 点。保留 `runtime/artifacts`（工具进程自身的 stderr/工作区产物——这部分数据 records 中没有，删除即永久丢失）。

### 模型原始流改 opt-in

环境变量 `RELAY_KERNEL_DEBUG` **精确匹配 `"1"`** 时开启：`model-stream.jsonl` 与 `model.err.log` 写入会话目录 `kernel/`。其他任何取值（含 `"0"`/`"true"`/未设置/空串）均为关闭；关闭时不创建文件。

### private/ 路径收敛

`private/<component>/{tools,mcps}/<name>/` 收敛为 `private/{tools,mcps}/<name>/`：移除 component 目录层与 `_unknown` 兜底。`shared/` 保留。`kernel.log` 保留在会话根：承载恢复告警等内核自身诊断，始终写入，体积小，不与 records 重复。

### 诊断区脱离布局版本门禁

`kernel.log`、`kernel/`、`private/`、`shared/` 统一定性为**可丢弃的诊断/工作区**：session.json 的 `version` 只管 `session.json`/`manifest.json`/`records/` 三者的结构与语义。旧会话遗留的本轮删除类文件自然成为死文件——不清理、不报错。

### 诊断写入失败降级

诊断文件（含 `kernel.log`、`kernel/` 下文件）写入失败（如只读目录、磁盘满）仅降级处理：可尝试记入 `kernel.log`，`kernel.log` 本身写失败则静默丢弃。**绝不影响 turn 主流程**——诊断写入路径不得向上返回错误、不得中断模型/工具循环。

### 判定原则

未来新增诊断写入时适用以下原则（规则化见约束规则 AR 表）：

1. **对话/工具交互数据 → records/**：records 是唯一事实源，交互数据不落第二处。
2. **调试脚手架 → opt-in 开关，默认关**：诊断性写入必须有开关且默认关闭。
3. **永不写第二份与 records 重复的调用历史**：重复即冗余写成本 + 双源不一致风险。

---

## 备选方案

### 方案 A：opt-in（本决策）

- 优点：消除重复写入与每帧磁盘写成本；诊断能力保留（`RELAY_KERNEL_DEBUG=1` 可随时开启）；与九家调研的多数派实践一致；records 唯一事实源原则贯彻到底。
- 缺点：未开开关时发生的模型异常无原始流可回溯，只能依赖 records 中的错误记录（BR-010）与事后复现。

### 方案 B：全删，含模型流

- 优点：政策最简单，无任何诊断写路径。
- 缺点：模型调用远程、非确定、付费、不可重放，「模型为什么这样表现」是最高频调试问题；全删后失去最后手段。relay 是源系统，无上游兜底。不采用。

### 方案 C：保持 always-on

- 优点：零改动。
- 缺点：与 records 重复；每流式帧一次磁盘写；零消费方；八家多数派的实践证明不需要。不采用。

---

## 选择理由

方案 A 在「消除冗余写」与「保留调试最后手段」之间取得唯一合理平衡：与 records 重复的 tool/MCP 调用日志纯冗余（BR-010 已兜底失败记录），直接删除；模型原始流不与 records 重复（records 存归一化后的块，不含原始字节），但因只写不读、成本持续，降为 opt-in——开关保留是 relay 作为源系统的定位决定的（harness 可从上游重取，relay 不能）。private/ 收敛移除的是已被 `_unknown` 兜底证明不可靠的维度。诊断区脱离版本门禁则把这些文件的生命周期与布局演进解耦，避免每次诊断政策调整都牵连布局版本。

---

## 验证

本 ADR 为约定/标准类（数据政策与目录约定），按 devloop 规则不需要 spike 验证。

---

## 后果

### 正面

- records/ 成为交互数据无可争议的唯一事实源，双源不一致风险消除。
- 每流式 IPC 帧一次的磁盘写成本消除；模型流默认不再落盘。
- 新增诊断写入有明确判定原则可循，防止诊断文件再度无序增殖。
- private/ 目录结构简化，移除不可靠的 component 维度。
- 诊断区脱离版本门禁后，诊断政策调整不再牵连布局版本升级。
- 诊断写入失败只降级不影响主流程，诊断区所在文件系统异常（只读挂载等）不会击穿会话。

### 负面

- 未开 `RELAY_KERNEL_DEBUG` 时模型异常无原始流可回溯，只能依赖 records 错误记录与事后复现。
- 旧会话遗留的 stream/history/model-stream 文件成为死文件，占用磁盘但不清理（可接受，用户可手动删除）。
- 调试时需要显式设置环境变量并重跑会话，不如 always-on 即取即用。
- 诊断写入静默降级意味着极端情况下诊断缺失无任何告警信号。

---

## 约束范围

- 模块：`internal/session/tools.go`、`mcp.go`、`workspace.go`、`engine.go`（删除 Append 点与 helper）、`internal/runtime`（相关字段移除）、Spec [0001-relay](../spec/0001-relay.md)（会话目录表与 BR-012 同步修订）。
- 数据实体：会话目录布局中的诊断/工作区条目。
- 不受影响：`records/`、`manifest.json`、投影与恢复逻辑、profile 体系、模型运行时协议适配。本轮无布局版本升级。

---

## 约束规则

| 规则编号 | 规则 | 适用范围 | 违反时如何检出 |
|----------|------|---------|--------------|
| AR-001 | 禁止写与 records 重复的调用历史：任何 tool/MCP/模型交互数据只落 records/ 一处 | internal/session、internal/ipc 写路径 | grep 检查无 stream.jsonl/history.jsonl 写路径；code review |
| AR-002 | 新增 always-on 诊断文件必须经本 ADR 修订明确豁免；默认只允许 opt-in 开关后的诊断写入 | 全部内核写路径 | PR 审查核对新增写文件调用点 + CI grep 白名单 |
| AR-003 | `RELAY_KERNEL_DEBUG` 精确匹配 `"1"` 才开启；未开启时 `kernel/` 下不得产生任何文件（含空文件） | internal/session | 单元测试覆盖取值 `"1"`/`"0"`/`"true"`/未设置四种情形，断言仅 `"1"` 产生文件 |
| AR-004 | 诊断区文件（`kernel.log`、`kernel/`、`private/`、`shared/`）不得参与投影、恢复与布局版本门禁；session.json `version` 只管 session.json/manifest.json/records/ | internal/session、internal/storage | 单元测试删除诊断区文件后会话可正常恢复；code review |
| AR-005 | `private/` 路径固定为 `private/{tools,mcps}/<name>/`，禁止恢复 component 目录层或类似兜底维度 | internal/session/workspace.go | 单元测试断言目录形状；code review |
| AR-006 | 诊断写入失败仅降级（可尝试记 kernel.log，再失败则静默），不得向上返回错误、不得影响 turn 主流程 | 全部诊断写路径 | 单元测试以只读目录触发写失败，断言 turn 正常完成；code review |

---

## 修订记录

| 日期 | 修订内容 | 修订原因 |
|------|---------|----------|
| 2026-07-29 | 初稿 | BL-0006 DESIGN |
| 2026-07-29 | 独立审查后修订：AR-002 检出方式改为可执行表述（PR 审查 + CI grep 白名单）；RELAY_KERNEL_DEBUG 语义写死为精确匹配 "1"（AR-003 同步）；新增诊断写入失败降级决策与 AR-006 | 审查意见 3 条 |
