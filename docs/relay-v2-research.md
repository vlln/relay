# relay v2 设计调研：Agent Kernel 抽象参考

> 调研日期：2026-07-23
> 调研范围：pi-mono, grok-build, harness-adapter, loopflow
> 目标：为 relay 下一个大版本提炼设计原则

---

## 1. 核心结论

relay 的哲学是三层分离：

```
Kernel (无状态解释器) → Profile (文件定义的 agent) → Session (运行时实例)
```

经过对四个项目的调研，relay v2 应采纳以下设计方向：

1. **session 线性化**（来自 harness-adapter ADR-0005）
2. **session 关系两维化**（来自 harness-adapter ADR-0005）
3. **agent profile 单文件化**（来自 loopflow 的 agent 定义模式）
4. **hook 按 agent profile 声明**（来自 grok-build 的 hook 事件类型 + relay 已有的进程隔离）
5. **循环保持纯函数**（来自 pi-mono 的 agentLoop 模式）

---

## 2. 各项目的关键设计贡献

### 2.1 pi-mono — 循环的纯函数化

**贡献**：`agentLoop()` 是纯函数，不持有状态，只搬运数据。

```
输入: AgentContext (投影好的上下文) + AgentLoopConfig (回调接口) + StreamFn
     ↓
循环: while (有工具调用或待处理消息) {
        调用 LLM → 执行工具 → 追加结果 → 检查中断
     }
     ↓
输出: EventStream<AgentEvent>
```

**对 relay 的启示**：
- relay 的 `turnLoop.Run()` 已经遵循这个模式
- pi-mono 的 `AgentLoopConfig` 作为扩展点界面：所有行为定制（消息转换、工具执行、中断注入）通过接口注入，循环本身不感知——relay 的 `TurnPolicy` 接口应延续这个方向
- pi-mono 的 steering/followUp 双队列机制值得保留：steering 在 turn 之间注入，followUp 在 agent 停止后注入

**不采用的部分**：
- pi-mono 的 Profile/Session 合并（AgentHarness 同时承载定义和状态）——与 relay 的三层分离哲学矛盾
- pi-mono 的工具是内存对象——relay 的工具是外部进程

### 2.2 grok-build — Hook 事件体系 + Agent 文件定义

**贡献 A**：完整的 hook 事件类型体系

```
SessionStart, UserPromptSubmit, PreToolUse, PostToolUse,
PostToolUseFailure, PermissionDenied, Stop, StopFailure,
Notification, SubagentStart, SubagentStop, SubagentEnd,
PreCompact, PostCompact, SessionEnd
```

每个 hook 是外部进程，通过 JSON stdin/stdout IPC 通信。支持 matcher（正则过滤）、order（排序）、timeout、onFail（block/ignore）。

**贡献 B**：Agent 定义从文件加载

```
.grok/agents/<name>.md  →  AgentDefinition  →  AgentBuilder  →  Agent
```

YAML frontmatter 声明 name/description/tools/permission/hooks/model，Markdown body 是系统提示词。

**对 relay 的启示**：
- hook 事件类型应作为 relay 的参考清单——当前 relay 有 7 种，grok 有 14 种，应补充 `StopFailure`、`PermissionDenied`、`SubagentStart/Stop`、`PostCompact`
- grok 的 hook 从全局路径发现（`~/.grok/hooks/`），relay 的 hook 从 agent profile 声明——这是正确的差异：relay 的 hook 是 agent 身份的一部分
- grok 的 `AgentDefinition` 文件解析模式已经被 relay 的 `agent.json` + `SYSTEM.d/` 采用

**不采用的部分**：
- grok 的 SessionActor 是上帝对象（持有几十个运行时状态字段）——relay 的 Session 应该薄，状态在 event log
- grok 的工具是 trait 实现（编译进 binary）——relay 的工具是外部进程

### 2.3 harness-adapter — Session 线性化与两维关系

这是对 relay 影响最大的项目。

**贡献 A：Session 一律线性（ADR-0005）**

```
record 只用 seq，删除 parentId/tree 结构
一切分叉（rewind、编辑重发、重试）一律产出新 session
```

核心洞察来自 git 模型：commit 不可变且线性，分支/HEAD 是可变指针，DAG 是算出来的视图。

**贡献 B：两维关系模型**

```
lineage（历史维）："我的历史从哪里来"
  - forked_from：锚在 agent 侧 record 之后，分叉后首条是新的用户输入
  - sibling_attempt：锚在 user_message 之后，同一个 prompt 的多次回答

invocation（调用维）："谁创建了我"
  - 正链：tool_result.sessionIds（父→子）
  - 回链：manifest.invocation（子→父）
```

**贡献 C：Task = 派生概念**

```
Task = lineage 组 + HEAD 指针
Task 不是存储实体，由 sessions + lineage 边计算得出
存储层只有 Session 和 Relation 两类实体
```

**贡献 D：AHS 记录类型**

```
content records: user_message, assistant_message, harness_message,
                 tool_call, tool_result
state records:   turn_boundary, model_change, compaction, goal_update
```

**对 relay 的启示**：
- **这是 relay v2 最重要的架构决策来源**：relay 当前的 session 模型基于 pi-mono 的 tree 结构（fork/branch），应改为线性 session + 两维关系
- relay 的 kernel event log 已经接近 AHS 的 record 模型，但需要对齐类型定义
- relay 的 session fork 应改为 `lineage` 边（产出新 session，不内部分支）
- relay 的 subagent 调用应改为 `invocation` 边（tool_result 正链 + manifest 回链）
- 关系存储应如 ADR-0005 所述：纯派生索引，可从 sessions + manifests 完全重建

### 2.4 loopflow — Agent Profile 单文件化

**贡献**：Agent 定义是一个 Markdown 文件

```markdown
---
name: default
description: Default agent
---
You are a helpful assistant. Answer concisely.
```

一个 loop 是一个目录：`workflow.py` + `agents/`（Markdown 定义文件）+ `workflow.py`（编排逻辑）。

**对 relay 的启示**：
- relay 的 agent profile 已经是一个目录（`agent.json` + `model.json` + `SYSTEM.d/*.md` + `tools.json` + `hooks.json`）
- loopflow 的单文件化思路可以启发 relay：将 agent 的核心定义（身份 + 提示词 + 模型偏好）合并为一个 Markdown 文件，工具和 hooks 声明保持独立文件
- 但 relay 的 agent 定义比 loopflow 更复杂（需要声明工具运行时、hooks、MCP 服务器），完全单文件化不现实——保持"一个目录 = 一个 agent"即可

---

## 3. relay v2 建议架构

### 3.1 三层分离

```
┌─────────────────────────────────────────────────────────┐
│ Layer 1: Profile（纯数据，文件加载而来）                    │
│                                                         │
│ agents/<name>/profile.md    ← 身份 + 提示词 + 模型偏好     │
│ agents/<name>/tools.json    ← 工具运行时声明               │
│ agents/<name>/hooks.json    ← hook 声明                   │
│ agents/<name>/skills/       ← skill 目录                  │
│ agents/<name>/mcp.json      ← MCP 服务器声明               │
│                                                         │
│ Profile 可序列化、可分发、可版本控制                        │
└─────────────────────────────────────────────────────────┘
                         │
                         │ LoadProfile(path)
                         ▼
┌─────────────────────────────────────────────────────────┐
│ Layer 2: Session（运行时实例，状态在 event log）            │
│                                                         │
│ Session 持有：                                            │
│   profile  *Profile          // 只读引用                  │
│   eventLog *EventLog         // 唯一真源（追加型）          │
│   model    ModelRuntime      // LLM 调用                 │
│   tools    ToolRegistry      // 外部进程管理              │
│   hooks    HookRegistry      // 外部进程管理              │
│                                                         │
│ Session 不持有：                                          │
│   permissions, goal_tracker, memory, compaction 状态      │
│   （这些从 event log 投影，或作为独立服务）                  │
└─────────────────────────────────────────────────────────┘
                         │
                         │ Session.Run(prompt)
                         ▼
┌─────────────────────────────────────────────────────────┐
│ Layer 3: Loop（纯函数）                                   │
│                                                         │
│ func RunLoop(ctx, projector, model, recorder, policy) {  │
│     for {                                                │
│         drainSteering()                                  │
│         req := projector.Build()  // 从 event log 投影    │
│         resp := model.Generate(req)                      │
│         recorder.Append(resp)     // 追加到 event log     │
│         if no tool calls: break                          │
│         for each tool call:                              │
│             result := tools.Execute(call)                │
│             recorder.Append(result)                      │
│     }                                                    │
│ }                                                        │
│                                                         │
│ 循环不持有状态，只搬运数据                                  │
└─────────────────────────────────────────────────────────┘
```

### 3.2 Session 模型：线性 + 两维关系

```
Session 内部：线性 record 序列，仅用 seq 索引
Session 之间：
  lineage 边    — "历史从哪来"（fork/rewind 一律成新 session）
  invocation 边 — "谁创建了我"（subagent 调用关系）

Task = lineage 组 + HEAD 指针（派生视图，非存储实体）
```

### 3.3 事件类型对齐

```
relay 当前               →  relay v2（对齐 AHS）

KernelEventTypeMessage       user_message / assistant_message /
                             harness_message / tool_call / tool_result
KernelEventTypeCompaction    compaction
KernelEventTypeBranchSummary → 删除（用 lineage 边替代）
KernelEventTypeLeaf          → 删除（用 HEAD 指针替代）
KernelEventTypeSession       → 提升为 Manifest 层
KernelEventTypeSessionInfo   → 合并到 Manifest
KernelEventTypeModelChange   model_change
KernelEventTypeOptionsChange → 合并到 model_change 或作为 record 上的 model 字段
```

### 3.4 Hook 事件类型扩展

```
relay 当前           →  relay v2

SessionStart           SessionStart
UserPromptSubmit       UserPromptSubmit
PreToolUse             PreToolUse
PostToolUse            PostToolUse
Stop                   Stop
PreCompact             PreCompact
SessionEnd             SessionEnd
                       PostToolUseFailure   [新增]
                       PermissionDenied     [新增]
                       StopFailure          [新增]
                       SubagentStart        [新增]
                       SubagentStop         [新增]
                       PostCompact          [新增]
```

### 3.5 Manifest 结构

```go
type Manifest struct {
    SessionID      string
    Profile        string            // agent profile 引用
    Harness        string            // "relay"
    HarnessVersion string
    AHSVersion     string            // "1.0"
    CWD            string
    Model          string
    Provider       string            // optional
    Git            *GitInfo          // optional
    Title          string            // optional
    Lineage        *Lineage          // 历史维回链
    Invocation     *Invocation       // 调用维回链
    Stats          *ManifestStats    // 本 session 独占统计
}

type Lineage struct {
    Type        string  // "forked_from" | "sibling_attempt"
    SessionID   string
    AtRecordID  *string // 有值=锚定, null=锚点不可得, 缺省=从头重试
}

type Invocation struct {
    SessionID   string
    AtRecordID  string  // 父 session 中 spawning tool_call 的 recordId
}
```

---

## 4. 与现有 relay 的差异分析

| 维度 | relay 当前 | relay v2 建议 |
|---|---|---|
| session 模型 | tree 结构（fork/branch 在 session 内部） | 线性 session + lineage 边 |
| 分支表达 | BranchSummaryEntry + LeafEntry | lineage 边 + HEAD 指针 |
| subagent 关系 | 隐式（通过 session 的 parent 字段） | invocation 边（正链 + 回链） |
| record 结构 | 含 parentId 的树结构 | seq 唯一结构字段，线性 |
| 关系存储 | 嵌入在 session tree 中 | 独立派生索引（relations.jsonl） |
| hook 类型 | 7 种 | 13 种 |
| manifest | 分散在 session 元数据中 | 独立 Manifest 对象 |
| Task 概念 | 不存在 | lineage 组 + HEAD 指针 |

---

## 5. 迁移路径

### Phase 1：Session 线性化（破坏性变更）

1. record 删除 `parentId`，仅保留 `seq`
2. fork 操作改为产出新 session + lineage 边
3. BranchSummary 改为 lineage 边的属性
4. LeafEntry 改为 HEAD 指针

### Phase 2：两维关系

1. 引入 Manifest 层（lineage + invocation 两个可选回链）
2. tool_result 增加 `sessionIds` 正链
3. 关系存储改为派生索引
4. 引入 Task 视图（lineage 组 + HEAD 拼接）

### Phase 3：Hook 扩展 + Profile 完善

1. 补充 hook 事件类型
2. 对齐 AHS record 类型
3. profile 目录结构优化

---

## 6. 参考

- pi-mono: `packages/agent/src/agent-loop.ts` — 纯函数循环设计
- grok-build: `crates/codegen/xai-grok-hooks/src/event.rs` — hook 事件类型体系
- harness-adapter: `docs/adr/0005-linear-sessions.md` — session 线性化与两维关系
- harness-adapter: `src/schema/record.ts` — AHS record 类型定义
- harness-adapter: `src/schema/manifest.ts` — Manifest 结构
- loopflow: `docs/adr/0002-architecture.md` — agent profile 目录结构
- relay: `docs/design/01-what-is-relay.md` — relay 核心哲学
---

## 7. 补遗（2026-07-28）：harness-adapter ADR-0006 推翻了 ADR-0005

本文档前文（§3.2 / §5.1）依据的是 harness-adapter ADR-0005「一切分叉产新 session」的线性模型，并将其推荐为 relay v2 最重要的决策来源。**该推荐已过时**：harness-adapter 在 ADR-0006（`docs/adr/0006-multi-branch-directory.md`）中推翻了 ADR-0005，原因是实现中暴露的根本缺陷——

1. 树结构在磁盘上不存在：分支只是 manifest lineage 元信息，物理上看不到分支；
2. 删源即断：rewind session 只存后缀、共享前缀沿回链拼接，源 session 删除后路径断裂；
3. HEAD 藏在派生索引里，靠时间戳启发式猜测，不是显式状态。

ADR-0006 落地的替代模型（**session 内多分支目录**）：`records/<branch>.jsonl` 每分支一个文件（行序即序，无 parentId），`manifest.json` 显式持有 `HEAD{branch, recordId}` 与 `branches` 注册表 `{parentBranch, parentRecordId}`；rewind = 注册新分支 + 移动 HEAD，不产生新 session；fork = 跨 session 复制，lineage 降为可选元信息（无结构依赖）。同时 relations.jsonl 等派生索引全部退役。

ADR-0006 动机一节明确：受 relay-go 的 kernel/events.jsonl 启发，但刻意不复制其「控制在数据层混入」的做法。

**对 relay v2 的修正结论**：应采用 ADR-0006 的 session 内多分支目录模型，而非 ADR-0005 的线性 session 模型。relay 是活写系统（rewind 后要继续写新消息），session 内分支使热写路径保持在单文件 append，HEAD.recordId 可从分支文件末行派生，崩溃一致性无需额外机制。此修正已固化为 relay 的 ADR-0002（`docs/adr/0002-storage-multibranch.md`）。
