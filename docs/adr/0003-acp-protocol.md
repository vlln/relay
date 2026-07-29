---
title: ADR-0003 对外协议唯一化为 ACP v1
description: 自定义 ingress/egress 帧协议整体替换为 ACP v1（JSON-RPC 2.0 / NDJSON / stdio）+ `_relay/*` 扩展方法（rewind/navigate/edit/tree/fork），一进程一会话，旧 rpc 协议删除不并存。
type: adr
status: proposed
created: 2026-07-29T08:00:00Z
---

# ADR-0003: 对外协议唯一化为 ACP v1 —— `_relay/*` 扩展承载树能力

关联 backlog：BL-0007（附带消解 BL-0002 ready 收尾不对称）。关联 Spec：[0001-relay](../spec/0001-relay.md)（BR-011、US-006）。替代：[docs/design/11-kernel-io.md](../design/11-kernel-io.md)（本 ADR accepted 后标记 superseded；[10-ipc.md](../design/10-ipc.md) 的部件 JSONL 成帧底座仍现行，不受影响）。字段级接口定义见 [interface/0001-acp.md](../interface/0001-acp.md)（本轮迭代产出）。

---

## 背景

relay 当前对外协议是自定义的 ingress/egress JSONL 帧协议（`--mode rpc`，设计见 [11-kernel-io.md](../design/11-kernel-io.md)）。BL-0007 的调研确认其存在五个结构性缺陷：

1. **无握手**：client 连上即开始发帧，没有 initialize 阶段，双方无从确认对方身份与版本。
2. **无协议版本**：协议演进无法协商，任何变更都是破坏性变更。
3. **无能力协商**：client 无法得知 agent 支持哪些方法（如树能力、permission），只能盲发试错。
4. **错误坍缩为字符串**：所有错误以 `error` 帧的 message 字符串传达，无错误码，client 无法程序化区分错误类型（如「会话不存在」与「参数非法」）。
5. **同步靠约定模拟**：请求-响应靠 id 回显 + `ready` 帧收尾模拟，且存在不对称——tree ingress 不回 ready（BL-0002），harness 需为单个方法特殊处理。

此外还有两处协议外/预留未接线：会话生命周期（创建/恢复/列举）在协议外的 CLI 层，client 无法经协议枚举或恢复会话；工具审批的 `toolCallId`/`approved` 字段预留但从未接线。

ACP（Agent Client Protocol）是广泛采用的开放标准：harness-adapter 项目对九家 harness 的调研确认 Grok / Kimi / Devin / Cursor / Gemini 等原生支持；Grok 的 ACP 原生实现验证了「ACP `session/update` 流即轨迹」的架构可行。ACP v1 自带 JSON-RPC 2.0 错误码体系、initialize 握手与协议版本协商、capability 双向协商、`_` 前缀扩展方法与 `_meta` 扩展字段——上述五个缺陷在 ACP 中均有标准答案。

---

## 决策内容

### 线协议

ACP v1 稳定版（`protocolVersion=1`），JSON-RPC 2.0 / NDJSON / stdio / UTF-8。ACP v2 Draft 不实现：其 fs/terminal 移除、session/load 废除、patch 语义变动大，待稳定后另行评估。

### 进程模型

**一进程一会话**。CLI `--mode acp` 替换 `--mode rpc`；会话绑定仍在进程启动期完成（`--session`/`--resume`/`--continue`/`--fork`/`--no-session` 语义不变）。`session/new` 每进程只受理一次：进程已绑定会话时，首次 `session/new` 幂等返回绑定会话 id（视为同一次受理）；第二次及以后回 JSON-RPC 错误（错误码留 [interface/0001-acp.md](../interface/0001-acp.md) 定义）。

### 标准方法支持面

支持：

| 方法 | 语义 |
|------|------|
| `initialize` | 协议版本协商 + capabilities 双向交换；`authMethods` 回空数组 |
| `session/new` | 创建会话；每进程只受理一次：进程已绑定会话时，首次调用幂等返回绑定会话 id（视为同一次受理），第二次及以后回 JSON-RPC 错误（码位留 [interface/0001-acp.md](../interface/0001-acp.md) 定义） |
| `session/load` | 恢复既有会话：重放全部历史为 `session/update` 流（复用存储层路径投影；重放范围为**活跃路径投影**，不含其他分支）；仅当请求 sessionId 等于进程绑定会话时成功，否则回 `-32002` Resource not found；`initialize` 响应宣告 `loadSession` capability |
| `session/prompt` | 推进一个 turn |
| `session/cancel` | notification：内核 abort 当前 turn，进行中的 prompt 请求以 `stopReason: "cancelled"` 收尾 |
| `session/set_config_option` | `category=model` → 落 `model_change` record；`category=model_config`/`thought_level` → 落 `model_options_change` record；响应回完整配置状态（wire 以 `configId` 为键，取值为目标 option 的 value id；category 仅内核侧归属 record 类型，不作为线协议正确性依据） |

不支持（capability 一律不宣告，未宣告即不支持）：`authenticate`/`logout`、`session/resume`、`session/close`、`session/list`、`session/delete`、`fs/*`、`terminal/*`、`elicitation/*`（relay 工具直接读写本地工作区，不需要 client 代理文件系统与终端）。

### `_relay/*` 扩展方法

树能力走合规的 `_` 前缀扩展方法；不识别扩展的 client 按规范回 `-32601`（对 request）或忽略（对 notification），天然降级为线性 agent：

| 方法 | 语义 |
|------|------|
| `_relay/rewind` | `targetId` + 可选 `summarize` → 移动 HEAD 回到历史某点；`summarize` 时旧分支落 `branch_summary` record |
| `_relay/navigate` | `targetId` → 切换既有分支（移动 HEAD） |
| `_relay/edit` | `targetId` → 返回被编辑消息原文供 client 重填，从其前驱继续 |
| `_relay/tree` | 返回树投影：`activeLeafId` + `nodes` |
| `_relay/fork` | 复制当前活跃路径派生新会话，返回 `newSessionId` |

字段级入参/出参/错误码的权威定义在 [interface/0001-acp.md](../interface/0001-acp.md)，本 ADR 只定方法集与语义。上游 ACP 正讨论 `session/fork` RFD，relay 跟踪以期未来收敛。

### 能力公告

`initialize` 响应的 `agentCapabilities._meta` 携带：

```json
{"relay": {"rewind": true, "navigate": true, "edit": true, "tree": true, "fork": true}}
```

### `session/update` 事件映射

| 内核事件 | ACP notification |
|----------|------------------|
| assistant 消息 | `agent_message_chunk`：跟随模型流——流式 delta 期间多个 chunk 共享同一 messageId；无中间 delta 的响应（一次性返回）以单 chunk 整消息发出 |
| thinking | `agent_thought_chunk` |
| tool_use 块 | `tool_call` + `tool_call_update` 状态机（pending → in_progress → completed/failed；ACP v1 ToolCallStatus 仅此四态，turn 取消时 agent 侧终态发 failed，「cancelled」标记是 client 本地行为） |
| tool_result 块 | `tool_call_update`（status + content） |
| usage | `usage_update`（`used` = 当前上下文窗口占用 token 数（投影口径），`size` = 上下文窗口上限，`cost` 可选（累计成本）） |
| 模型/选项变更 | `config_option_update` |
| 会话名变更 | `session_info_update` |
| compaction | 扩展 notification `_relay/compaction`（`summary`/`firstKeptEntryId`/`tokensBefore`）——ACP 无此概念，compaction 是 agent 内部行为 |
| branch_summary | `agent_message_chunk` 说明性消息 + `_meta{"relay/branchSummary": {fromId}}` |

### permission 桥接

PreToolUse hook 返回 ask 决策 → 内核向 client 发 `session/request_permission`，options 四种 kind：`allow_once`/`allow_always`/`reject_once`/`reject_always`；client 回 cancelled（turn 已取消）时按拒绝处理。内核不维护 allow_always/reject_always 记忆：「always」语义由 client 自行对后续请求自动应答实现（ACP 原生语义），内核每次 ask 都重新发 `session/request_permission`。补上旧协议预留未接线的工具审批通道。

### steer 移除

turn 中注入能力放弃。等价操作 = `session/cancel` + 重新 `session/prompt`。steer 路由与落轨迹逻辑一并删除。

### 错误模型

JSON-RPC 标准错误码（`-32700`/`-32600`/`-32601`/`-32602`/`-32603`）+ ACP 自定义（`-32800` Request cancelled / `-32000` Auth required / `-32002` Resource not found）+ relay 自定义 `-32003` busy（turn 进行中收到 `session/prompt`，旧协议 busy 帧的对应物，落在 JSON-RPC 实现定义段 `-32000`~`-32099` 内）。relay 自定义错误码（`-32003`/`-32004`/`-32005`）全表以 [interface/0001-acp.md](../interface/0001-acp.md) 错误码总表为准。

### 旧协议移除（不并存）

`--mode rpc`、contracts 的 `IngressType*`/`EgressType*` 帧词汇（含 configure 帧——其能力由 `session/set_config_option` 承接）、ingress router、egress sink 的旧帧形状全部删除。interactive / print / stream-json 三种本地模式保留（改从内核事件流渲染）。`tests/e2e` harness 重写为 ACP client。

### 零依赖

ACP server 仅使用 Go 标准库（`encoding/json`、`bufio`、`io`），不引入第三方 JSON-RPC 库。非功能约束：单二进制零依赖分发（见 Spec 0001 非功能指标章）。

### 不动的部分

内核核心（records / manifest / 投影 / turn 循环 / hook 调度）、`internal/ipc` 部件底座、模型运行时。本次变更只替换 wire 适配层。

---

## 备选方案

### 方案 A：ACP v1 + `_relay/*` 扩展（本决策）

- 优点：标准开放协议，生态内现有 client（编辑器、编排层 harness）免定制接入；握手/版本/能力协商/错误码均为现成答案；`_` 前缀扩展合规，不识别扩展的 client 天然降级为线性 agent；Grok 已验证 ACP `session/update` 流承载轨迹可行。
- 缺点：迁移面大（wire 层整体重写 + e2e harness 重写）；一进程一会话模型要求编排层以进程为会话单元；树能力在标准方法之外，依赖扩展方法承载，需长期维护 `_relay/*` 契约。

### 方案 B：保留自定义协议，补握手/版本/错误码

- 优点：改动面最小，无迁移成本。
- 缺点：生态为零，客户端仍需定制适配；等于把 ACP 已解决的标准问题（握手、协商、错误码、permission、取消）重新发明一遍，且每次发明都是私有答案。

### 方案 C：直接上 ACP v2 Draft

- 优点：一步到位对接未来版本。
- 缺点：v2 未稳定，语义变动大（load 废除、patch 语义）；官方建议双栈过渡，同时维护 v1+v2 两套协议面，风险与成本都高。不采用，待 v2 稳定后另行评估。

### 方案 D：内核保持旧协议，外挂 acp-adapter 进程

- 优点：内核零改动，协议适配外置。
- 缺点：违反单二进制零依赖分发定位；adapter 需重复实现路径投影等逻辑，或经 IPC 回内核取数——复杂度外移而非消除，且多一个进程生命周期要管理。不采用。

---

## 选择理由

方案 A 是唯一同时解决五个结构性缺陷（无握手、无版本、无能力协商、错误无码、同步靠约定）且带来生态收益的方案：relay 从「只有自家 harness 能驱动」变为「任何 ACP client 可驱动」，树能力经合规扩展方法保留，不认识扩展的 client 自动获得线性 agent——降级路径是规范行为而非特例处理。方案 B 重造标准问题且生态为零；方案 C 押注未稳定草案；方案 D 破坏单二进制定位且复杂度不减少。一进程一会话模型与 relay 现状（进程启动期绑定会话）天然吻合，迁移不需动内核核心，只替换 wire 层。Grok 的扩展方法未用 `_` 前缀属不合规先例，relay 走合规路线以保证生态互操作。

---

## 验证

本 ADR 含「ACP server 仅用 Go 标准库手写可达」的声明，需最小验证代码确认 JSON-RPC 2.0/NDJSON 收发、方法路由与取消语义成立。验证分支 `spike/acp-stdlib-server`（从 develop 拉出，保留不合并，已 push origin）。

| 验证项 | 复现步骤 | 结论 | 经验 | 验证 Branch |
|--------|---------|------|------|------------|
| NDJSON 帧读写 + 非法行回 -32700 | `go test ./internal/acp/ -run TestSpikeNDJSONParseError` | 可行 | 用 `bufio.Reader.ReadBytes` 而非 Scanner（64KB token 上限）；空白行 TrimSpace 跳过；parse error 响应 id=null；每帧解码进新 struct（json.Unmarshal 对缺席字段不清零） | spike/acp-stdlib-server |
| initialize / session/new 请求-响应 | `go test ./internal/acp/ -run 'TestSpikeInitialize\|TestSpikeSessionNew'` | 可行 | protocolVersion=1 + capabilities 骨架握手成立 | spike/acp-stdlib-server |
| notification 判别 + 未知方法回 -32601 | `go test ./internal/acp/ -run TestSpikeUnknownMethod` | 可行 | 判别规则：Method 非空+无 id=notification、有 id=request、无 Method+有 id=response；ID 字段用非指针 `json.RawMessage`（`*RawMessage` 下 `"id":null` 与无 id 不可区分）；notification 序列化 id 必须 omitempty | spike/acp-stdlib-server |
| 并发请求 id 配对 | `go test ./internal/acp/ -run TestSpikeConcurrentIDPairing -race`（20 并发） | 可行 | 单读循环 + per-request goroutine + 写锁串行化 | spike/acp-stdlib-server |
| session/prompt 流式 chunk + end_turn | `go test ./internal/acp/ -run TestSpikePromptEndTurn` | 可行 | 多 chunk 共享 messageId、全部 chunk 先于响应发出 | spike/acp-stdlib-server |
| session/cancel 中断进行中 prompt | `go test ./internal/acp/ -run 'TestSpikeCancelInterruptsPrompt\|TestSpikeCancelIdleSessionIsNoop'` | 可行 | cancelCh per-prompt 重建；`close(ch)` 而非 send；空闲 cancel 为 no-op；被中断 prompt 原路响应 stopReason=cancelled | spike/acp-stdlib-server |
| 双向 agent→client request（permission 桥接） | `go test ./internal/acp/ -run TestSpikeRequestPermissionRoundTrip` | 可行 | pending 配对 key 必须用线上字节形式 `string(rawID)` | spike/acp-stdlib-server |

验证命令：`go test ./internal/acp/ -run Spike -v -race -count=1`，9/9 PASS；全仓 `go test ./...` PASS；`go vet` 干净；go.mod 未新增 require（零第三方依赖声明成立）。验证环境：Go 1.26.5，darwin/arm64。验证代码为原型（非生产实现），位于 spike 分支 `internal/acp/spike_server.go` + `spike_server_test.go`（9 个测试）。刻意未做（留 DEVELOP 增量）：行长度上限、写队列背压、-32602 params 校验、JSON-RPC batch、日志。

---

## 后果

### 正面

- 任何 ACP client（编辑器、编排层 harness）免定制接入 relay；握手/版本/能力协商/错误码全部标准化。
- `_relay/*` 扩展方法保留 rewind/navigate/edit/tree/fork 树能力，不识别扩展的 client 天然降级为线性 agent。
- 工具审批通道接线（`session/request_permission` ↔ PreToolUse ask），旧协议预留字段的悬案关闭。
- BL-0002（tree 无 ready 收尾）随旧协议消亡自然消解。
- 会话生命周期进入协议面（`session/new`/`session/load`），不再依赖协议外 CLI 层。
- e2e harness 重写为 ACP client 后，测试面与真实 client 行为同构。

### 负面

- wire 层整体重写 + contracts 帧词汇删除 + e2e harness 重写，迁移面不小于存储 v2。
- 旧 rpc 协议不并存，下游 harness 必须随版本同步迁移，无过渡期。
- `_relay/*` 扩展契约成为新的长期维护责任；上游 `session/fork` RFD 若落地，需评估收敛。
- turn 中注入（steer）能力移除，需要该交互的 caller 改用 cancel + re-prompt 两段式。
- 一进程一会话模型下，编排层多会话管理成本转移到进程管理上。

---

## 约束范围

- 模块：`internal/acp`（新建，ACP server 适配层）、`internal/contracts`（删除 Ingress/Egress 帧词汇）、`internal/session`（steer 路由删除、permission 桥接、ingress handlers 改经 ACP 适配层）、`cmd/relay`（`--mode acp` 替换 `--mode rpc`）、`internal/runtime`（本地模式渲染改从内核事件流）、`tests/e2e`（harness 重写为 ACP client）。
- 数据实体：会话生命周期操作、Turn、工具审批（Spec 0001 BR-011、US-006、模块表同步修订）。
- 不受影响：内核核心（records/manifest/投影/turn 循环/hook 调度）、`internal/ipc` 部件底座、模型运行时、profile 体系、storage。

---

## 约束规则

| 规则编号 | 规则 | 适用范围 | 违反时如何检出 |
|----------|------|---------|--------------|
| AR-001 | 对外线协议只允许 ACP v1 + `_relay/*` 扩展；禁止恢复或新增任何自定义帧协议入口 | cmd/relay、internal/acp | grep 检查无 `--mode rpc` / IngressType / EgressType 残留；e2e 走 ACP client |
| AR-002 | relay 私有方法必须以 `_` 前缀命名（`_relay/*`）；`_meta` 自定义 key 使用 `relay` 或 `relay/` 前缀命名空间 | internal/acp | 单元测试遍历方法注册表与 `_meta` 产出断言命名规则；code review |
| AR-003 | ACP server 仅使用 Go 标准库，禁止引入第三方 JSON-RPC 或协议库 | internal/acp、go.mod | `go mod tidy` + CI 检查 go.mod 依赖集不增长；import 审查 |
| AR-004 | `session/new` 每进程只受理一次：进程已绑定会话时首次调用幂等返回绑定会话 id；第二次及以后必须回 JSON-RPC 错误而非创建新会话 | internal/acp | 单元测试断言已绑定进程首次 `session/new` 返回绑定会话 id、第二次返回错误 |
| AR-005 | 未在 `initialize` 响应中宣告 capability 的方法，一律按未支持处理（回 `-32601` 或忽略），禁止静默支持 | internal/acp | 单元测试对未宣告方法发请求断言 `-32601` |
| AR-006 | `session/update` 事件映射以本 ADR 决策内容表为准；`_relay/compaction` 等扩展 notification 不得混入标准 notification 形状 | internal/acp | e2e 断言事件序列形状；code review |
| AR-007 | 不提供 turn 中注入；steer 路由与落轨迹逻辑删除后不得复活 | internal/session、internal/acp | grep 检查无 steer 残留；code review |

---

## 修订记录

| 日期 | 修订内容 | 修订原因 |
|------|---------|----------|
| 2026-07-29 | 初稿 | BL-0007 DESIGN |
| 2026-07-29 | 独立审查后修订：AR-002 与 `_meta` 示例统一（`relay` 或 `relay/` 前缀）；session/new 幂等语义精化（决策内容 + AR-004）；session/load 重放范围写死为活跃路径投影；set_config_option 括注 wire 以 option id 为键；旧协议移除点名 configure 帧；permission 桥接补 always 语义归属 client | 审查意见 6 条 |
| 2026-07-29 | AC 审查发现的 ACP 事实修正：set_config_option wire 字段更正为 `configId`（取值为目标 option 的 value id）；`usage_update` 的 `used` 更正为当前上下文占用 token 数（投影口径）并补 `cost` 可选；`agent_message_chunk` 删除不存在的「流式关闭」概念（内核恒定 stream:true），改为「无中间 delta 的响应以单 chunk 整消息发出」；tool_call 状态机补注 ACP v1 ToolCallStatus 仅四态、turn 取消终态发 failed | AC 审查意见 4 条 |
| 2026-07-29 | 验证段回填：spike/acp-stdlib-server 七项验证全部「可行」（9/9 测试 PASS），标准库手写 ACP server 声明成立 | spike 验证完成 |
| 2026-07-29 | 错误模型段补注：relay 自定义错误码（-32003/-32004/-32005）全表以 interface/0001-acp.md 错误码总表为准 | interface/0001-acp.md 独立审查修复 |
