---
doc_type: design
title: "CLI"
---

# CLI

`relay` 内置一个基础命令行界面,用于脚本、smoke test、简单交互和暴露 kernel ingress/egress 协议。复杂人机界面属于外部 frontend/caller,例如 TUI。

本文定义 `relay` 自带命令行 surface 的职责:它有哪些 flags、如何映射到内核 ingress、提供哪些运行模式。

## 1. CLI 的定位

基础 CLI 不定义 agent 逻辑,不拥有 provider wire format,也不承载复杂交互策略。agent 加载、profile 解析、会话和 provider/tool/hook 调用都在 `relay` runtime 内。基础 CLI 只做三件事:

- 解析 flags,决定 agent 与会话。
- 按所选模式,把用户输入序列化为内核 ingress。
- 把内核 egress 渲染为文本或逐行 JSON。

复杂 frontend/caller 可以直接驱动 `relay --mode rpc` 或 `relay --mode stream-json`,而不需要链接 Go 代码。

## 2. Flags

`relay` flags 收束为会话选择与模式控制,不承载 agent 定义。agent 的能力、行为、工具在 profile 里(见 [02-agent-profile](./02-agent-profile.md)),不在命令行。

| Flag | 含义 |
|---|---|
| `--agent <name>` | 要绑定的 agent profile 名,经三层发现解析(见 [03-loading-and-materialization](./03-loading-and-materialization.md) 第 2 节)。**创建新会话时必需**;恢复已有会话时可选。 |
| `--session <id>` | 指定会话 ID,恢复已有会话。ID 支持完整 UUID 或前缀匹配。 |
| `--resume`, `-r` | 从最近会话恢复。 |
| `--continue`, `-c` | 继续最近一次会话。 |
| `--fork <id>` | 从指定会话 fork 出一个新会话(见 [04-session-and-trace](./04-session-and-trace.md) 第 9 节)。 |
| `--name <name>` | 为新会话指定显示名称。不影响会话 ID,仅用于人类可读。 |
| `--mode <mode>` | 运行模式:`interactive`(默认)、`print`、`stream-json`、`rpc`。 |
| `--no-session` | 临时会话,不持久化,退出后丢弃。 |
| `[prompt...]` | 位置参数,作为初始 prompt 发送给 agent。 |

`--agent` 与 `--session`/`--resume`/`--continue` 的关系:创建新会话时 `--agent` 必需(指定要绑定的 profile);恢复已有会话时,绑定的 profile 已在会话记录中,`--agent` 可选。

## 3. 模式

`relay` 提供四种运行模式,对应不同的内核 ingress/egress 使用方式:

- **interactive** —— 交互式 REPL。`relay` 读取用户输入,逐条发 `prompt` 帧;内核 egress 的 `message` 文本渲染到终端。支持 `steer`(中途注入,见 [11-kernel-io](./11-kernel-io.md) 第 3.1 节)。
- **print** —— 单回合。`relay` 发一条 `prompt` 帧,等待 `result` 帧,输出最后一条 assistant 消息的文本,退出。对应 `-p`。
- **stream-json** —— 单回合,流式 JSON。`relay` 发一条 `prompt` 帧,把 egress 流的每个事件逐行 JSON 输出到 stdout。caller(如另一个 agent)可据此解析完整事件流。
- **rpc** —— 长驻的双向 JSON 帧通道。`relay` 把 stdin 的 JSON 行原样转发为 ingress 帧,把 egress 帧原样 JSON 行输出到 stdout。caller 在此模式下可发全部 ingress 类型(驱动、变更、导航、查询)。

四种模式共用同一套内核 ingress/egress,区别只在 `relay` 的输入侧如何序列化、输出侧如何渲染。这是 11-kernel-io 第 7 节"传输无关"的消费者侧体现:帧契约不变,CLI 模式改变的是 caller 的使用方式。

## 4. 会话生命周期

`relay` 根据 flags 决定会话的创建、恢复、或 fork:

- 无 `--session`/`--resume`/`--continue`/`--fork` → 创建新会话,必需 `--agent`。
- `--session <id>` → 查找并恢复已有会话。若会话不存在且 `--agent` 已给,则创建。
- `--resume` → 列出最近会话供选择,或直接恢复最近一个。
- `--continue` → 恢复最近一个会话,继续其上下文。
- `--fork <id>` → 从指定会话 fork 出新会话,新会话以源会话的活跃路径为初始分支。
- `--no-session` → 创建临时会话,退出后不落盘。

`relay` 不实现会话列表的持久化——它从 `~/.relay/sessions/` 目录读 metadata 来发现最近会话。

## 5. Runtime 进程

`relay` 是 runtime 进程,不是一个再拉起同仓库内 kernel 子进程的薄包装。它把 flags 翻译为会话选择和初始 ingress,随后在同一进程内运行内核循环。

`rpc` 模式下,`relay` 经 stdin/stdout 暴露 kernel ingress/egress JSONL 帧。外部 frontend/caller 可以把 `relay` 作为后端进程长期持有,也可以由更高层 broker 对多个下游 caller 扇出(见 [12-orchestration-boundary](./12-orchestration-boundary.md))。

## 6. 边界归属

基础 CLI surface 属于 `relay` runtime 的用户入口,但复杂界面与编排仍在 runtime 之外。

[11-kernel-io](./11-kernel-io.md) 定义的中性帧契约仍然是 frontend/caller 与内核之间的稳定边界:任何理解 ingress/egress 契约的外部 caller 都可以驱动 `relay`。`relay` 自带命令行只是最小入口,不是唯一界面。
