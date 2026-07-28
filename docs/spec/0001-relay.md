---
title: Spec 0001 — relay 内核现状规格
description: relay 单进程 agent 内核与 CLI 的现状规格：profile 加载、会话与事件轨迹、执行循环、模型运行时、tool/hook、IPC、ingress/egress。
type: spec
status: active
version: 1
created: 2026-07-28T07:05:00Z
---

---

# 概要设计

## 一、项目概述

本 Spec 描述 relay 接入 devloop 时的**现状**：一个单进程 agent 内核加内置 CLI，加载文件定义的 agent profile，驱动模型/工具循环，把会话记录为 append-only 事件轨迹。业务目标与用户范围见 [Vision](../vision.md)，此处不重复。

范围边界：本 Spec 只覆盖内核自身（`relay` runtime 与 CLI）；多 agent 编排、TUI、托管服务属于内核之外的层，不在本 Spec 内（见 [12-orchestration-boundary.md](../design/12-orchestration-boundary.md)）。

本 Spec 是提取与索引，不重复设计细节。各机制的权威描述在 docs/design/：

- 核心命题与边界：[01-what-is-relay.md](../design/01-what-is-relay.md)
- Agent 定义契约：[02-agent-profile.md](../design/02-agent-profile.md)
- 加载与物化：[03-loading-and-materialization.md](../design/03-loading-and-materialization.md)
- 会话与事件轨迹：[04-session-and-trace.md](../design/04-session-and-trace.md)
- 事件字段级契约：[04a-events-jsonl-contract.md](../design/04a-events-jsonl-contract.md)
- 执行循环：[05-execution-loop.md](../design/05-execution-loop.md)
- 模型运行时：[06-model-runtime.md](../design/06-model-runtime.md)
- 工具 / Hook / 技能：[07-tool.md](../design/07-tool.md)、[08-hook.md](../design/08-hook.md)、[09-skill.md](../design/09-skill.md)
- IPC 与内核 I/O：[10-ipc.md](../design/10-ipc.md)、[11-kernel-io.md](../design/11-kernel-io.md)
- 压缩：[13-compaction.md](../design/13-compaction.md)
- CLI：[14-cli.md](../design/14-cli.md)

---

## 二、用户故事

| 编号 | 角色 | 需求 | 目的 | 优先级 |
|------|------|------|------|--------|
| US-001 | 本地开发者 | 用 `--agent` 指定一个 profile 跑一个 agent 会话（interactive / print / stream-json / rpc 四种模式） | 运行并观测一个文件定义的 agent | P0 |
| US-002 | 本地开发者 / caller | rewind 回到会话历史某点，从该点沿新分支继续；也可 navigate 切换既有分支、edit 重填某条 user 消息从其前驱继续 | 无损探索不同方向，旧分支完整保留 | P0 |
| US-003 | caller | fork 当前会话，以当前活跃路径为唯一起点派生独立新会话 | 在现有上下文基础上并行演进，两个会话互不影响 | P1 |
| US-004 | agent 作者 | 在 profile 的 `model.json` 声明模型 alias 与推理参数（采样、推理档位、压缩阈值）；部署方在模型注册表把 alias 解析为 HTTP target；运行中可经 `configure` 帧换模型、改选项 | agent 定义与部署解耦，推理行为可声明、可动态调整、可随分支回退 | P0 |
| US-005 | 本地开发者 | 长会话上下文逼近阈值时自动压缩（或经 `PreCompact` hook 调整参数/覆盖摘要），原始历史仍留在轨迹中 | 在有限上下文窗口内维持长会话，历史无损、可审计 | P1 |

---

## 三、模块划分

| 模块 | 提供的能力 | 拥有的数据实体 | 目录路径 | 优先级 |
|------|-----------|--------------|---------|---------|
| Profile 加载与物化 | 三层发现解析 profile 与 skill 引用、extends 链叠加、编译期校验、物化有效 profile 并以内容哈希写入缓存 | 源 Profile、有效 Profile（缓存） | `internal/profile` | P0 |
| 事件轨迹存储 | events.jsonl 只追加读写（逐条 fsync）、事件索引与树查询、活跃叶管理（`SetLeaf`/`ActivePath`/`CopyPathTo`）、fork 路径复制 | 事件轨迹（events.jsonl）、活跃叶指针 | `internal/storage` | P0 |
| 会话与执行循环 | 会话工作区创建/恢复、上下文窗口与有效定义投影、Worker turn 循环、Operator 压缩管理、rewind/fork/navigate 处理、hook 调度与失败策略、工具调用与 MCP 适配 | 会话目录、session.json、Turn | `internal/session` | P0 |
| 模型运行时 | 模型注册表加载与 alias 解析、三种标准 HTTP 协议适配（openai-chat / openai-responses / anthropic-messages）、流式响应归一化、超时与单 target 重试 | 模型注册表（Registry / ModelTarget） | `internal/llm` | P0 |
| 部件 IPC 底座 | JSONL 成帧、短时调用（hook）与长驻监管（tool runtime）两种进程模式、超时控制 | 部件进程（tool runtime、hook 进程句柄） | `internal/ipc` | P0 |
| 契约词汇 | 事件类型常量、ingress/egress 帧类型常量、中性消息与模型选项结构定义 | 事件/帧类型词汇（`KernelEventType*` / `IngressType*` / `EgressType*`） | `internal/contracts` | P0 |
| 压缩提示词 | 默认摘要提示词与 handoff 模板、profile 内提示文件加载 | 压缩提示词（`DefaultSummaryPrompt` / `DefaultHandoffTemplate`） | `internal/compaction` | P1 |
| CLI 与 egress 渲染 | flags 解析、四种运行模式、会话选择（`--session`/`--resume`/`--continue`/`--fork`）、egress 文本/JSON 渲染 | 运行模式与渲染器（`EgressSink` 实现） | `cmd/relay`、`internal/runtime` | P0 |

依赖方向：`cmd/relay` → {session, profile, storage, runtime}；session → {profile, storage, llm, ipc, compaction} → contracts；`internal/runtime`（egress 渲染）只依赖 contracts。依赖单向、无环。每个数据实体有且只有一个 owning 模块，其他模块经其接口访问。

---

# 详细设计

## 四、数据模型

本节描述接入 devloop 时的**现状**模型，后续迭代可能修订。字段级完整契约见 [04a-events-jsonl-contract.md](../design/04a-events-jsonl-contract.md)，语义见 [04-session-and-trace.md](../design/04-session-and-trace.md)。

### 会话目录（`~/.relay/sessions/<id>/`）

会话在磁盘上是一个目录，`<id>` 为创建时生成的 UUID v4。布局定义在 `internal/session/workspace.go`（`Workspace`）。

| 条目 | 类型 | 约束 | 说明 |
|------|------|------|------|
| `session.json` | JSON 文件 | 必需 | 会话根元信息，见下表 |
| `events.jsonl` | JSONL 文件 | 必需 | 事件轨迹，唯一真源，append-only |
| `kernel.log` | 文本文件 | 可丢弃 | 内核诊断日志，不承载状态 |
| `kernel/` | 目录 | 可选 | 模型流式日志等内核私有诊断 |
| `private/<component>/` | 目录 | 可选 | 各组件的私有存储，按组件分组 |
| `shared/` | 目录 | 可选 | 会话级公共存储，跨组件可见 |

### session.json

| 字段 | 类型 | 约束 | 说明 |
|------|------|------|------|
| `version` | int | 必填 | 会话布局版本 |
| `createdAt` | string | 必填 | 创建时刻（RFC 3339） |
| `effectiveProfileHash` | string | 必填 | 绑定的有效 profile 内容哈希（缓存键） |
| `effectiveProfile` | string | 可选 | 有效 profile 路径，与哈希并存时须一致 |

### events.jsonl

JSONL 格式、UTF-8、只追加、每条写入后 fsync。**首行始终是会话头**（`type: "session"`），此后每行一个事件。所有事件（除会话头外）共享共同字段：

| 字段 | 类型 | 约束 | 说明 |
|------|------|------|------|
| `type` | string | 必填 | 事件类型，取值见下表 |
| `id` | string | 必填 | 8 位十六进制随机标识 |
| `parentId` | string\|null | 必填 | 父事件 id，根事件为 `null` |
| `timestamp` | string | 必填 | UTC 时间戳，RFC 3339 纳秒精度 |

现状事件类型共 8 种（常量定义在 `internal/contracts/types.go` 的 `KernelEventType*`）：

| 事件类型 | 投影角色 | 关键字段 | 说明 |
|----------|---------|---------|------|
| `session` | 结构 | `version`、`cwd`、`parentSession`、`forkedFromEntryId` | 会话头，承载创建元信息与 fork 来源 |
| `message` | 上下文窗口 | `message.role`、`message.content`、`message.usage`、`message.stopReason` | 对话消息（user/assistant），事件树主体；content 支持 text / tool_use / tool_result / thinking 四种块 |
| `leaf` | 结构 | `targetId` | 活跃叶指针；`targetId` 为 `null` 时叶指向自身 parent |
| `model_change` | 有效定义 | `model`、`contextWindow` | 模型切换（定义变更类） |
| `model_options_change` | 有效定义 | `options`（maxTokens、sampling、reasoning、cacheRetention 等） | 模型选项变更（定义变更类），与 `contracts.ModelOptions` 一致 |
| `session_info` | 元数据 | `name` | 会话名等元信息变更 |
| `branch_summary` | 投影变换 | `summary`、`fromId` | 离开旧分支时的摘要，投影中作为说明性消息 |
| `compaction` | 投影变换 | `summary`、`firstKeptEntryId`、`tokensBefore`、`messageCountBefore`、`details.handoffTemplate` | 压缩点；投影时摘要顶替 `firstKeptEntryId` 之前的历史 |

### profile 绑定

会话在创建时绑定一份物化后的**有效 profile**（展平继承链、编译系统提示与技能清单后的可运行定义，见 [03-loading-and-materialization.md](../design/03-loading-and-materialization.md)）。绑定经 session.json 的内容哈希引用指向有效 profile 缓存（`internal/profile`，`MaterializeEffectiveProfile*`），会话自身目录不内嵌定义副本；恢复会话要求其引用的有效 profile 仍在缓存中。

### 存储模型 v2（planned，关联 [ADR-0002](../adr/0002-storage-multibranch.md) / BL-0001）

本轮迭代（BL-0001）将存储模型迁移为多分支目录。目标数据模型如下，实施完成后本节将取代上方 events.jsonl 相关小节成为现状描述：

**manifest.json（每会话一份，原子写）**：`sessionId`、`createdAt`、`cwd`、`name?`、`lineage?{parentSession, atRecordId}`、`HEAD{branch, recordId}`（recordId 三态：`null` = 取分支末行；`""` = 分支起点；其他 = 指定 record）、`branches{<name>: {parentBranch, parentRecordId}}`（`main` 恒在）。

**records/\<branch\>.jsonl（每分支一个文件，append + fsync）**：纯数据 record，行序即序，无 parentId。record 共同字段 `{id, type, timestamp}`，5 种类型：

| record type | 说明 | owning 模块 |
|---|---|---|
| `message` | 对话消息（role/content/usage 等） | 事件轨迹存储 |
| `compaction` | 压缩摘要（summary/firstKeptEntryId 等） | 事件轨迹存储 |
| `branch_summary` | rewind 分支摘要，新分支首条 record | 事件轨迹存储 |
| `model_change` | 路径上模型变更（model/contextWindow?） | 事件轨迹存储 |
| `model_options_change` | 路径上推理选项变更（options） | 事件轨迹存储 |

新增数据实体：**Branch**（分支注册项，owning = 事件轨迹存储）、**HEAD**（活跃位置，owning = 事件轨迹存储）。`leaf`/`session_info`/`session` header 三类事件消除，去向分别为 HEAD、manifest.name、manifest 字段。rewind/navigate/edit 只写 manifest；rewind 后首次 append 隐式分叉（先建分支文件、后更新 manifest）。完整语义、崩溃一致性与协议兼容规则以 ADR-0002 为准。

---

## 五、业务规则

| 规则编号 | 描述 | 触发条件 | 约束 |
|----------|------|----------|------|
| BR-001 | 轨迹只追加 | 任何写入 events.jsonl | 既有事件不改写、不删除；每条写入后 fsync；压缩/分支只追加新事件，不触碰历史 |
| BR-002 | 活跃叶推进 | 追加事件 / 导航 | 正常追加的事件自动成为新活跃叶；唯有导航显式移动活跃叶（追加 `leaf` 事件）；`targetId` 为 `null` 时叶指向自身 parent |
| BR-003 | 活跃叶唯一 | 任一时刻 | 由最近一条 `leaf` 事件的 `targetId` 确定；无 `leaf` 事件时为最后一条非 `leaf` 事件的 id |
| BR-004 | 事件树完整 | 追加事件 | 每个事件的 `parentId` 必须指向已存在事件；会话头无 `parentId` 且唯一 |
| BR-005 | fork 只复制活跃路径 | fork 会话 | 复制当前活跃路径到新会话（事件获得新 id），新会话以该路径为唯一初始分支，不携带源会话其他分支；会话头记录 `parentSession` 与 `forkedFromEntryId` |
| BR-006 | 投影规则 | 生成上下文窗口 | 压缩摘要顶替其之前的历史消息；分支摘要作为说明性消息；被顶替的原始事件保留在轨迹中，不入当次投影 |
| BR-007 | 有效定义投影 | 定义变更事件 | 每个可变维度（模型、推理选项等）取活跃路径上最后一个对应变更事件，未触及维度保持初始快照；回到历史某点则定义自动回退 |
| BR-008 | profile 绑定快照 | 会话创建 | 会话绑定物化后的有效 profile（哈希引用）；源 profile 此后的修改不影响已绑定会话 |
| BR-009 | caller 接入不入轨迹 | caller 接入/离开 | 接入与离开是 run 级传输事件，只触发 SessionStart/SessionEnd hook，不写入 events.jsonl；注入的临时上下文随 run 消散 |
| BR-010 | 透明执行与失败记录 | 模型调用 / 工具执行 | 内核不解释工具参数与结果；模型、工具、hook 的失败作为带错误标记的事件记入轨迹，不做跨 endpoint fallback、不替部件掩饰失败 |

---

## 六、UI 约束

不适用。relay 是单进程内核加 CLI，无前端界面：交互面是终端文本与 JSONL 帧，复杂人机界面（TUI 等）属于内核之外的外部 caller，经 ingress/egress 契约接入（见 [11-kernel-io.md](../design/11-kernel-io.md)、[14-cli.md](../design/14-cli.md)）。页面结构、组件规范、视觉回归均不适用。

---

# 约束

## 七、非功能指标

无特殊要求（无量化指标）。理由：relay 是单进程本地 CLI 工具，性能取决于外部模型 HTTP 调用与外部部件进程，内核自身不承诺响应时间、并发数、uptime 类指标；正确性由事件契约与不变量（BR-001 至 BR-010）及测试保证。设计上唯一的硬性非功能约束是**零依赖部署**：内核以单一二进制分发、仅依赖标准库，外部能力全部经 IPC/HTTP 接入——这是架构约束而非量化指标。

---

## 八、依赖项

| 依赖 | 版本 | 用途 |
|------|------|------|
| LLM HTTP 服务（实现 openai-chat / openai-responses / anthropic-messages 三协议之一） | — | 模型推理，经运行时模型注册表解析 |
| 外部工具运行时进程 | — | 工具能力的实现（JSONL 契约） |
| 外部 hook 进程 | — | 生命周期干预（七个介入点） |
| MCP server（stdio / http / sse） | — | 运行时发现的工具 |
| Go 标准库 | — | 内核全部实现，无第三方依赖 |

---

## 九、术语表

| 术语 | 定义 | 代码标识符 |
|------|------|-----------|
| Session | 一份有效 profile 的一次连续存在；全部状态由事件轨迹承载，磁盘上是一个会话目录 | `KernelEngine`、`Workspace`（internal/session） |
| Profile | 一个 agent 的完整定义（agent.json、model.json、SYSTEM.d/、components/）；物化后为有效 profile，以内容哈希缓存 | `EffectiveProfile`、`MaterializeEffectiveProfile`（internal/profile） |
| Kernel | 无身份的解释器：加载定义、投影上下文、驱动模型/工具循环、维护轨迹 | `KernelEngine`、`relay`（cmd/relay） |
| Event Log | 会话的唯一真源，append-only 事件轨迹（events.jsonl） | `KernelEventLog`、`KernelEventType*`（internal/storage、internal/contracts） |
| Active Leaf | 活跃分支的末端，任一时刻唯一 | `activeLeafID`、`ActiveLeafID()`、`SetLeaf()`（internal/storage/eventlog.go） |
| Active Path | 从活跃叶沿父链回溯到根的事件序列，即会话时间线 | `ActivePath()`、`PathToRoot()` |
| Rewind | 回到历史某点，只移动活跃叶，不触碰既有事件 | `RewindLeafForUserMessage()`、`IngressTypeRewind`、`handleRewind` |
| Fork | 复制当前活跃路径派生独立新会话 | `ForkSession()`、`CopyPathTo()`、`IngressTypeFork` |
| Compaction | 不删减时间线地缩小上下文窗口：摘要顶替切点之前的历史 | `CompactionManager`、`AppendCompaction()`、`KernelEventTypeCompaction` |
| Ingress/Egress | caller 与内核之间的异步全双工帧流：ingress 为指令流，egress 为结果流 | `IngressEvent`、`EgressSink`、`IngressType*`、`EgressType*`（internal/contracts） |
| Turn | 一次完整交互：从输入指令到 agent 给出最终结果，由一个或多个 step 推进 | `TurnRunner`、`ExecuteTurn()`（internal/session/runner.go） |
| Handoff | 压缩摘要在投影中的呈现模板，使 agent 知晓被顶替的历史 | `DefaultHandoffTemplate`、`handoffTemplate`（internal/compaction） |
| Branch（v2） | 存储模型 v2 的分支：`records/<branch>.jsonl` 一个文件一条线，注册于 manifest.branches（parentBranch + parentRecordId） | 见 [ADR-0002](../adr/0002-storage-multibranch.md)（实施后取代 Active Leaf 体系） |
| HEAD（v2） | 存储模型 v2 的活跃位置：`{branch, recordId}`，recordId 三态（null=末行 / ""=分支起点 / 指定 record） | 见 [ADR-0002](../adr/0002-storage-multibranch.md) |
