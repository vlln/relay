---
doc_type: design
title: "CLI"
---

# CLI

CLI 是 relay 内核的主要 caller:一个薄壳,把命令行参数翻译成对内核的驱动,把内核的 egress 呈现给用户。

本文定义 CLI 的职责:它有哪些 flags、如何映射到内核 ingress、提供哪些运行模式。

## 1. CLI 的定位

CLI 不实现 agent 逻辑,不解析 profile,不管理 provider。这些全部在内核。CLI 只做三件事:

- 解析 flags,决定 agent 与会话。
- 拉起内核进程,经 stdin/stdout 收发 ingress/egress 帧(见 [11-kernel-io](./11-kernel-io.md))。
- 按所选模式,把 stdin 输入序列化为 ingress 帧,把 egress 帧渲染为输出。

CLI 是内核的消费者,不是内核的扩展。它的全部价值在于把"命令行"映射到"帧契约"。

## 2. Flags

CLI 的 flags 收束为会话选择与模式控制,不承载 agent 定义。agent 的能力、行为、工具在 profile 里(见 [02-agent-profile](./02-agent-profile.md)),不在命令行。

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

CLI 提供四种运行模式,对应不同的内核 ingress/egress 使用方式:

- **interactive** —— 交互式 REPL。CLI 读取用户输入,逐条发 `prompt` 帧;内核 egress 的 `message` 文本渲染到终端。支持 `steer`(中途注入,见 [11-kernel-io](./11-kernel-io.md) 第 3.1 节)。
- **print** —— 单回合。CLI 发一条 `prompt` 帧,等待 `result` 帧,输出最后一条 assistant 消息的文本,退出。对应 `-p`。
- **stream-json** —— 单回合,流式 JSON。CLI 发一条 `prompt` 帧,把 egress 流的每个事件逐行 JSON 输出到 stdout。caller(如另一个 agent)可据此解析完整事件流。
- **rpc** —— 长驻的双向 JSON 帧通道。CLI 把 stdin 的 JSON 行原样转发为 ingress 帧,把 egress 帧原样 JSON 行输出到 stdout。caller 在此模式下可发全部 ingress 类型(驱动、变更、导航、查询)。

四种模式共用同一套内核 ingress/egress,区别只在 CLI 的输入侧如何序列化、输出侧如何渲染。这是 11-kernel-io 第 7 节"传输无关"的消费者侧体现:帧契约不变,CLI 模式改变的是 caller 的使用方式。

## 4. 会话生命周期

CLI 根据 flags 决定会话的创建、恢复、或 fork:

- 无 `--session`/`--resume`/`--continue`/`--fork` → 创建新会话,必需 `--agent`。
- `--session <id>` → 查找并恢复已有会话。若会话不存在且 `--agent` 已给,则创建。
- `--resume` → 列出最近会话供选择,或直接恢复最近一个。
- `--continue` → 恢复最近一个会话,继续其上下文。
- `--fork <id>` → 从指定会话 fork 出新会话,新会话以源会话的活跃路径为初始分支。
- `--no-session` → 创建临时会话,退出后不落盘。

CLI 不实现会话列表的持久化——它从 `~/.relay/sessions/` 目录读 metadata 来发现最近会话。

## 5. 内核进程

CLI 与内核之间是进程边界:CLI 作为父进程,拉起 `relay-kernel` 子进程,经 stdin/stdout 的 JSONL 帧收发。

CLI 把 flags 翻译为内核的初始参数:agent 名、会话 ID、session 目录路径。内核启动后,CLI 按所选模式驱动 ingress/egress 循环。

内核进程随 CLI 退出而终止。`rpc` 模式下,CLI 可能作为 broker 长期持有内核进程,向多个下游 caller 扇出(见 [12-orchestration-boundary](./12-orchestration-boundary.md))。

## 6. 边界归属

CLI 是 relay 项目的消费者侧部件,不属于内核。

它实现了 [11-kernel-io](./11-kernel-io.md) 定义的中性帧契约的消费者侧:把"命令行"翻译成"帧",把"帧"渲染为"输出"。CLI 可以替换——任何理解了 ingress/egress 契约的 caller 都可以驱动内核。CLI 只是 relay 官方提供的一个薄壳,不是唯一入口。
