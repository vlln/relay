---
title: AC-0003 ACP 协议与诊断政策验收标准
description: 覆盖 ADR-0003（对外协议 ACP v1 化）与 ADR-0004（内核诊断数据政策）的验收标准：initialize 协商、会话生命周期、prompt 事件流、cancel、set_config_option、_relay/* 扩展、permission 桥接、诊断写入收缩、fork lineage。
type: ac
status: proposed
created: 2026-07-29T08:30:00Z
---

ACP 协议迁移（[ADR-0003](../adr/0003-acp-protocol.md)，BL-0007）、诊断数据政策（[ADR-0004](../adr/0004-diagnostics-policy.md)，BL-0006）与 fork lineage 修正（BL-0003）的验收标准。与 [0002-session-storage-v2](0002-session-storage-v2.md) 的关系：0002 是存储层语义（records/manifest/HEAD/分支）的权威，本文件不重复其场景，只覆盖 wire 层（ACP 方法 ↔ 内核操作映射）与诊断写入政策；涉及存储语义的预期（如 HEAD 哨兵、branch_summary 落盘时序）引用 0002 结论作断言。字段级入参/出参与错误形状的权威定义见 [interface/0001-acp.md](../interface/0001-acp.md)（本轮迭代产出）；本文档场景预期不依赖其具体字段形状。验证方式：自动化 = go test 断言（internal/acp 单测 / storage 单测 / e2e ACP client harness）；Agent 判定 = 语义判断。

---

# AC-0001: initialize 与能力协商（ADR-0003 initialize 行 / 能力公告节）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-N-1 | relay 以 `--mode acp` 启动，stdio 已连接 | 1. client 发送 `initialize` 请求（protocolVersion=1） | 响应含 `protocolVersion: 1`；`agentCapabilities.loadSession: true`；`agentCapabilities._meta.relay` = `{rewind:true, navigate:true, edit:true, tree:true, fork:true}`；`authMethods` 为空数组 | 自动化（internal/acp 单测 + e2e ACP client harness） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-B-1 | 同上 | 1. client 发送 `initialize`，protocolVersion 宣告大于 1（如 2） | 响应 `protocolVersion: 1`（agent 回自己支持的版本），不报错；后续按 v1 交互 | 自动化（internal/acp 单测） |
| AC-0001-B-2 | 同上 | 1. client 发送 `initialize`，protocolVersion 宣告小于 1（如 0） | 响应仍回 agent 支持的版本 `protocolVersion: 1`，agent 不报错；是否兼容由 client 判定（不兼容则 client 断开连接）；具体错误形状见 interface/0001-acp.md | 自动化（internal/acp 单测） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-E-1 | 连接建立但未完成 initialize | 1. 直接发送 `session/prompt` 请求 | 返回 JSON-RPC 错误响应，不执行 turn、records 不变（错误形状见 interface/0001-acp.md） | 自动化（internal/acp 单测） |
| AC-0001-E-2 | 已完成 initialize | 1. 发送 ADR-0003 宣告不支持的方法（如 `authenticate`、`session/list`、`fs/read_text_file`） | 返回 `-32601` Method not found（AR-005：未宣告 capability 即不支持） | 自动化（internal/acp 单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0001-F-1 | 连接已建立 | 1. 发送一行非法 JSON（非 NDJSON 帧，如 `{broken`） | 返回 `-32700` Parse error；连接不中断，后续合法帧仍可受理 | 自动化（internal/acp 单测） |

---

# AC-0002: session/new 与一进程一会话（AR-004）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-N-1 | relay 以 `--mode acp` 启动且启动期未绑定会话（无 `--session`/`--resume`/`--continue`/`--fork`），已完成 initialize；cwd 存在 | 1. client 发送 `session/new`（cwd + mcpServers） | 响应含 `sessionId`（= 进程绑定会话 id）；磁盘上创建对应会话目录（session.json/manifest.json/records/main.jsonl） | 自动化（e2e ACP client harness） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-B-1 | 进程以 `--session <id>` 绑定既有会话启动，已完成 initialize | 1. client 发送 `session/new`；2. 再次发送 `session/new` | 第 1 次幂等返回进程绑定会话的同一 `sessionId`（视为同一次受理），不创建新会话目录；第 2 次返回 JSON-RPC 错误（码位见 interface/0001-acp.md），会话状态不变（ADR-0003 AR-004） | 自动化（internal/acp 单测） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-E-1 | 进程启动期未绑定会话，已成功受理一次 `session/new` | 1. 再次发送 `session/new` | 返回 JSON-RPC 错误，不创建第二个会话；已有会话目录与 records 不变（AR-004） | 自动化（internal/acp 单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0002-F-1 | 进程启动期未绑定会话，已完成 initialize | 1. 发送 `session/new`，cwd 指向不存在的路径 | 返回 JSON-RPC 错误；不产生任何会话目录；连接保持可用 | 自动化（internal/acp 单测） |

---

# AC-0003: session/load 历史重放（ADR-0003 session/load 行）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-N-1 | 进程绑定会话 S（active path 含 user/assistant/tool_use/tool_result 序列），已完成 initialize | 1. client 发送 `session/load`，sessionId = S | 先收到 `session/update` notification 流：重放范围为活跃路径投影（不含其他分支），消息角色与块类型序列和 active path 的 records 一一对应；update 流结束后才收到 `session/load` 成功响应 | 自动化（e2e ACP client harness 断言事件序列与 records 逐条比对） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-B-1 | 进程绑定空会话（records/main.jsonl 无任何 record） | 1. 发送 `session/load`，sessionId = 绑定会话 | 零条 `session/update`，直接收到成功响应 | 自动化（internal/acp 单测） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-E-1 | 进程绑定会话 S | 1. 发送 `session/load`，sessionId 为不存在的 id 或其他会话 id | 返回 `-32002` Resource not found；不发出任何 `session/update` | 自动化（internal/acp 单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0003-F-1 | 绑定会话目录损坏：manifest.json 缺失，或 session.json 的 version 为不支持的布局版本 | 1. 发送 `session/load` | 返回 JSON-RPC 错误（manifest 解析错误 / "unsupported session layout version"）；错误前未发出任何 `session/update`（无部分重放） | 自动化（internal/acp 单测 + storage 单测构造损坏目录） |

---

# AC-0004: prompt turn 与 session/update 事件流（AR-006）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-N-1 | 已绑定会话，模型可用（流式输出开启），无进行中 turn | 1. 发送 `session/prompt`（文本块） | turn 期间收到 ≥1 个 `agent_message_chunk`（流式 delta 期间多个 chunk 共享同一 messageId）与 `usage_update`（`used` = 当前上下文窗口占用 token 数（投影口径），`size` = 上下文窗口上限）；prompt 响应 `stopReason: "end_turn"` | 自动化（e2e ACP client harness + mock 模型） |
| AC-0004-N-2 | 同上，模型响应含 tool_use 且工具执行成功 | 1. 发送 `session/prompt` | 事件序列含 `tool_call`（status: pending → in_progress）后接 `tool_call_update`（status: completed，含 content）；状态机不回退（completed/failed 之后无新状态）；响应 `stopReason: "end_turn"` | 自动化（e2e ACP client harness 断言状态序列合法） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-B-1 | mock 模型一次性返回完整响应（无中间 delta） | 1. 发送 `session/prompt` | assistant 消息以单个 `agent_message_chunk` 承载整消息发出；messageId 语义与流式多 chunk 情形一致（同一消息同一 id） | 自动化（internal/acp 单测 + mock 模型） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-E-1 | 一个 turn 进行中（prompt 请求未响应） | 1. 再发送 `session/prompt` | 第二个请求返回 `-32003` busy；原 turn 继续执行并以 `stopReason` 响应收尾，其事件流不受干扰 | 自动化（internal/acp 单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0004-F-1 | 模型 target 不可达 / 返回错误 | 1. 发送 `session/prompt` | 失败经 BR-010 作为带错误标记的事件落入 records；prompt 响应携带错误信息；不产生半截 assistant 成功消息 | 自动化（e2e ACP client harness + 故障模型 mock） |

---

# AC-0005: session/cancel（ADR-0003 session/cancel 行）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-N-1 | 一个 turn 进行中（模型流式输出中） | 1. 发送 `session/cancel` notification（sessionId = 绑定会话） | 内核 abort 当前 turn；进行中的 prompt 请求以 `stopReason: "cancelled"` 响应收尾 | 自动化（e2e ACP client harness + 慢速 mock 模型） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-B-1 | 无进行中 turn | 1. 发送 `session/cancel` notification | 无错误产生（notification 无响应）；会话状态不变，后续 `session/prompt` 受理并执行 | 自动化（internal/acp 单测） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-E-1 | cancel 已完成（原 prompt 已以 cancelled 收尾） | 1. 立即发送新的 `session/prompt` | 新 turn 受理并执行至 `stopReason` 收尾，不返回 `-32003` busy（cancel 后无残留 busy 状态） | 自动化（e2e ACP client harness） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0005-F-1 | turn 进行中且存在未完成工具调用（`tool_call` 已发，in_progress） | 1. 发送 `session/cancel` | 未完成工具调用收到对应 `tool_call_update` 终态 failed（ACP v1 ToolCallStatus 仅 pending/in_progress/completed/failed，cancelled 标记是 client 本地行为）；prompt 响应 `stopReason: "cancelled"` | 自动化（e2e ACP client harness） |

---

# AC-0006: session/set_config_option（ADR-0003 set_config_option 行；wire 字段为 `configId`，区别于 request_permission 应答的 `optionId`）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-N-1 | 已绑定会话，model.json 声明了 ≥2 个模型 alias | 1. 发送 `session/set_config_option`，configId=目标模型 option 的 value id（指向另一有效模型 alias，内核归属 category=model） | 活跃分支落一条 `model_change` record（含新 model 与 contextWindow）；client 收到 `config_option_update` 推送；响应含完整配置状态（全部维度当前值） | 自动化（internal/acp 单测 + storage 单测断言 record） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-B-1 | 已绑定会话 | 1. 发送 `session/set_config_option`，configId=有效 thought_level（或 model_config）档位的 value id（内核归属对应 category） | 落 `model_options_change` record（仅含该维度 options 变更）；未触及维度（模型 alias、其余 options 字段）保持原值；响应含完整配置状态 | 自动化（internal/acp 单测 + storage 单测断言有效定义投影 BR-007） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-E-1 | 已绑定会话 | 1. 发送 `session/set_config_option`，configId 为未知值（未在配置状态中宣告的 value id） | 返回 JSON-RPC 错误；records 不落任何变更 record；有效定义不变 | 自动化（internal/acp 单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0006-F-1 | 已绑定会话 | 1. 发送 `session/set_config_option`，configId 指向未在 model.json 声明的模型 alias 对应的 value id | 返回 JSON-RPC 错误；无 `model_change` record 落盘；后续模型请求仍使用原模型 | 自动化（internal/acp 单测 + storage 单测） |

---

# AC-0007: `_relay/*` 扩展方法（ADR-0003 `_relay/*` 扩展方法表）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0007-N-1 | 绑定会话含 ≥3 条 message，HEAD 在分支末尾 | 1. 发送 `_relay/rewind`，targetId=某条历史 user 消息 id，summarize=true | 落盘时序：新分支文件创建且首条为 `branch_summary` record → manifest 注册分支并移动 HEAD（与 0002 AC-0002-N-2 一致）；响应成功；client 收到说明性 `agent_message_chunk`（`_meta{"relay/branchSummary": {fromId}}`） | 自动化（internal/acp 单测 + storage 单测） |
| AC-0007-N-2 | 会话含多分支 | 1. 发送 `_relay/navigate`，targetId=另一分支上的 record id | manifest HEAD 切换到目标分支；不写任何 record；响应成功 | 自动化（internal/acp 单测 + storage 单测） |
| AC-0007-N-3 | 会话含多分支 | 1. 发送 `_relay/tree` | 响应含 `activeLeafId` + `nodes` 树投影（schema 与 0002 AC-0006-N-2 的 TreeNodes 一致） | 自动化（internal/acp 单测） |
| AC-0007-N-4 | 会话含多条 record | 1. 发送 `_relay/fork` | 响应含 `newSessionId`；新会话目录创建，active path 复制到其 records/main.jsonl（recordId 不变），源会话不变 | 自动化（e2e ACP client harness） |
| AC-0007-N-5 | 会话含 user 消息 U（非首条） | 1. 发送 `_relay/edit`，targetId=U | HEAD 移动到 U 的前驱位置；响应含 U 的原内容（供 client 重填） | 自动化（internal/acp 单测） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0007-B-1 | 会话含多条 message | 1. 发送 `_relay/rewind`，targetId=分支首条 user 消息 | HEAD 状态与 0002 AC-0002-B-1 结论一致（recordId 空串 = 分支起点哨兵，沿分支投影为空）；响应成功；后续 `_relay/tree` 的 activePath 为空 | 自动化（storage 单测 + internal/acp 单测） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0007-E-1 | 已完成 initialize | 1. 发送未知 `_relay/*` 方法（如 `_relay/checkpoint`）或任意未知方法（如 `foo/bar`） | 返回 `-32601` Method not found；会话状态不变 | 自动化（internal/acp 单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0007-F-1 | 绑定会话含多条 record | 1. 发送 `_relay/rewind`，targetId 不存在 | 返回错误（entry not found）；manifest 不变，HEAD 保持原位置 | 自动化（internal/acp 单测 + storage 单测） |

---

# AC-0008: permission 桥接（session/request_permission ↔ PreToolUse ask）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0008-N-1 | 绑定会话的 profile 配置了返回 ask 决策的 PreToolUse hook；turn 触发对应工具调用 | 1. 发送 `session/prompt`；2. 收到 `session/request_permission` 后回 `allow_once` | 请求含四种 kind 的 options（allow_once/allow_always/reject_once/reject_always）与 toolCall 信息；工具实际执行；`tool_call_update` completed 且结果作为 tool_result 落入 records | 自动化（e2e ACP client harness + 测试 hook） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0008-B-1 | 同上 | 1. 回 `allow_always`；2. 同会话内再次触发同一工具的 ask | 本次工具执行并落 records；第 2 次 ask 内核仍重新发出 `session/request_permission`（内核不维护 always 记忆，always 语义由 client 自行自动应答实现，ADR-0003 permission 桥接节；client 自动应答时内核视角无差别） | 自动化（e2e ACP client harness） |
| AC-0008-B-2 | 同上 | 1. 回 `reject_always`；2. 同会话内再次触发同一工具的 ask | 本次工具不执行，拒绝作为工具结果落 records；第 2 次 ask 内核仍重新发出 `session/request_permission`（记忆语义同 B-1） | 自动化（e2e ACP client harness） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0008-E-1 | 同 N-1 | 1. 收到 `session/request_permission` 后回 `reject_once` | 工具不执行；拒绝作为工具结果（带拒绝标记）落入 records；turn 继续推进至收尾 | 自动化（e2e ACP client harness） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0008-F-1 | permission 请求已发出，turn 随后被 cancel | 1. client 对 `session/request_permission` 回 `cancelled` | 按拒绝处理（工具不执行）；原 prompt 响应 `stopReason: "cancelled"`；会话可继续受理新 prompt | 自动化（e2e ACP client harness） |

---

# AC-0009: 诊断数据政策（ADR-0004，AR-001~AR-006）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0009-N-1 | 未设 `RELAY_KERNEL_DEBUG`，新会话 | 1. 运行一个完整 turn（含工具调用） | 会话目录下不存在 `kernel/` 目录（含空目录，AR-003）；不存在 `private/**/kernel/stream.jsonl` 与 `private/**/kernel/history.jsonl`；`kernel.log` 存在（始终写入） | 自动化（e2e ACP client harness 断言目录形状） |
| AC-0009-N-2 | 设 `RELAY_KERNEL_DEBUG=1`，新会话 | 1. 运行一个完整 turn | `kernel/model-stream.jsonl` 被写入且非空 | 自动化（e2e ACP client harness） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0009-B-1 | 旧会话目录遗留死文件：`private/<component>/tools/<name>/kernel/stream.jsonl`（旧 component 层布局） | 1. 打开会话并运行一个 turn | 会话打开成功；死文件原样保留（不删除、不改写、不报错）；新产生的 private 路径为 `private/{tools,mcps}/<name>/`（无 component 层，AR-005） | 自动化（e2e ACP client harness 构造遗留目录） |
| AC-0009-B-2 | 会话目录存在 | 1. 删除 `kernel.log` 与 `kernel/` 后重新打开会话 | 会话恢复成功，投影与 records 一致（诊断区不参与投影/恢复/版本门禁，AR-004） | 自动化（storage 单测） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0009-E-1 | 分别设 `RELAY_KERNEL_DEBUG` 为 `"0"`、`"true"`、空串 | 1. 各运行一个完整 turn | 三种取值均为关闭（ADR-0004：精确匹配 `"1"` 才开启，AR-003）：不创建 `kernel/` 目录与任何文件；turn 完成且 records 与开启时一致 | 自动化（e2e ACP client harness；本场景覆盖 "0"/"true"/空串，"1" 见 N-2，未设置见 N-1） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0009-F-1 | 设 `RELAY_KERNEL_DEBUG=1`，会话目录下 `kernel/` 路径不可写（如以只读目录占位） | 1. 运行一个完整 turn | 诊断写失败仅降级（ADR-0004 AR-006）：不向上返回错误、不中断模型/工具循环；turn 主流程完成（prompt 响应 stopReason=end_turn，records 完整落盘） | 自动化（e2e ACP client harness 构造只读目录） |
| AC-0009-F-2 | 设 `RELAY_KERNEL_DEBUG=1`，mock 模型返回错误 | 1. 运行一个 turn | turn 结束，错误经 BR-010 作为带错误标记的事件落入 records；`kernel/model.err.log` 存在且含错误记录 | 自动化（e2e ACP client harness + 故障模型 mock） |

---

# AC-0010: fork lineage 语义（BL-0003）

## 正常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0010-N-1 | 会话 S 含多条 record | 1. 发送 `_relay/fork`；2. 读取新会话 manifest.json | `lineage.parentSession` == 源会话 session id（与源会话目录名一致），非绝对路径；`lineage.atRecordId` == fork 时 HEAD 指向的 record id | 自动化（e2e ACP client harness + storage 单测） |

## 边界场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0010-B-1 | 会话 S fork 出会话 S1 | 1. 对 S1 再发送 `_relay/fork` 得 S2；2. 读取 S2 的 manifest | S2 的 `lineage.parentSession` == S1 的 session id（直接源会话），非 S 的 id（链式 fork 只记直接父） | 自动化（storage 单测） |
| AC-0010-B-2 | 非 fork 新建会话 | 1. 读取其 manifest.json | 无 `lineage` 字段（lineage 仅存在于 fork 会话） | 自动化（storage 单测） |

## 异常场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0010-E-1 | 会话 manifest 的 `lineage.parentSession` 值与 sessions/ 下任何目录都不同名（指向不存在的会话） | 1. 打开该会话 | 会话打开成功，投影与 records 一致；lineage 值仅展示，不参与任何逻辑（不校验、不解引用） | 自动化（storage 单测） |

## 失败场景

| 编号 | 前置条件 | 操作步骤 | 预期结果 | 验证方式 |
|------|---------|---------|---------|---------|
| AC-0010-F-1 | v0.2.x 遗留会话（`lineage.parentSession` 为源会话目录绝对路径） | 1. 以本轮迭代二进制打开该会话并运行一个 turn | 会话打开成功，turn 完成，records 正常追加；遗留路径值原样保留（不改写、不迁移），仅展示不参与逻辑 | 自动化（storage 单测构造遗留 manifest） |
