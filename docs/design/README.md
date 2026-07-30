---
title: "relay 设计文档"
---

# relay 设计文档

文档从 agent 的定义出发,逐层向内:先理解一个 agent 是怎样一份定义,再理解内核如何加载、运行它,最后划清内核与编排的边界。

- [01-what-is-relay.md](./design/01-what-is-relay.md) — 核心命题:agent-agnostic 解释器,agent 即数据
- [02-agent-profile.md](./design/02-agent-profile.md) — agent 的完整定义:profile 契约规范
- [03-loading-and-materialization.md](./design/03-loading-and-materialization.md) — 内核如何把 profile 解析成可运行的 agent
- [04-session-and-trace.md](./design/04-session-and-trace.md) — 会话运行后的状态:事件树、活跃路径、分支、投影
- [05-execution-loop.md](./design/05-execution-loop.md) — 驱动 agent 的核心循环;Worker 与 Operator
- [06-model-runtime.md](./design/06-model-runtime.md) — 模型 alias、运行时注册表与标准 HTTP 协议边界
- [07-tool.md](./design/07-tool.md) — 工具作为外部进程接入与执行
- [08-hook.md](./design/08-hook.md) — 循环各阶段的声明式干预
- [09-skill.md](./design/09-skill.md) — 技能作为系统注入源,声明引用 + 中央存储
- [10-ipc.md](./design/10-ipc.md) — 部件与内核通信的 JSONL 底座
- [11-kernel-io.md](./design/11-kernel-io.md) — caller 驱动与观测内核的 ingress/egress 契约（**superseded by ACP v1，v0.3.0 起沿用仅为历史记录**）
- [12-orchestration-boundary.md](./design/12-orchestration-boundary.md) — 为何多 agent 编排在内核之外
- [13-compaction.md](./design/13-compaction.md) — 压缩的机制与策略边界
- [14-cli.md](./design/14-cli.md) — CLI 作为内核的薄壳 caller:flags、模式、会话生命周期
