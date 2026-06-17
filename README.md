# relay-go

relay 单 agent 内核的 Go 实现。当前设计以 `docs/design/*` 为准。

## 快速开始

```bash
# 构建
cd ~/Project/relay-go
go build -o relay ./cmd/relay/
go build -o relay-kernel ./cmd/relay-kernel/

# 单轮调用（需要已存在的 agent profile）
./relay --agent minimal --mode print "hello world"

# 流式 JSON 输出
./relay --agent minimal --mode stream-json "hello"

# 交互/长驻 stdin 模式
./relay --agent minimal --mode interactive

# 会话恢复
./relay --session my-session --mode print "continue"

# 继续最近会话
./relay --continue --mode print "continue"
```

## 环境变量

| 变量 | 用途 |
|---|---|
| `RELAY_HOME` | relay 根目录，默认 `~/.relay` |
| `RELAY_SESSION_ID` | 指定要恢复或创建的会话 ID |
| `RELAY_EFFECTIVE_PROFILE_ROOT` | effective profile 哈希缓存目录；CLI 会默认设为 `$RELAY_HOME/.cache/effective-profiles` |

## 项目结构

```
relay-go/
├── cmd/relay/main.go                 # 薄 CLI caller，启动 relay-kernel 子进程
├── cmd/relay-kernel/main.go          # kernel 入口；仍保留部分兼容 CLI flags
└── internal/
    ├── cli/                           # 命令行 caller：flags、kernel 子进程、egress 渲染
    ├── contracts/                     # caller/provider/tool/hook 数据契约
    ├── storage/                       # 原子 fsync 写入、追加式 JSONL 存储
    ├── ipc/                           # JSONL 帧通道、子进程调用器、长驻进程监管
    ├── runtime/                       # 前台进程追踪、SIGINT 路由、EgressSink 实现
    ├── lifecycle/                     # refresh 流程的 re-exec
    ├── profile/                       # Agent profile 加载、继承链、effective profile 哈希缓存
    ├── provider/                      # Provider Gateway client（长驻 stdio JSONL）
    └── session/                       # Workspace、上下文投影、工具注册、Hook、turn runner、引擎
```

## 架构

内核只运行一个 agent。它负责 profile materialization、会话轨迹、上下文投影、
provider 调用、tool/hook 运行时调度与 compaction；不把工具名、provider wire
format 或多 caller 编排逻辑变成内核原语。

### Agent Profile

Agent profile 定义模型别名、系统提示、skills 与 components。真实 API 渠道、
key、endpoint 和 provider 协议映射由全局 Provider Gateway 管理。

启动新会话时，profile 会被 materialize 为哈希命名的 effective profile：
按文件名排序读取 `SYSTEM.d` 片段，编译为单个 `system.md`，复制 `model.json`
与 `prompts/`，并把参与的 components 编译为 effective profile 根目录下的
`tools.json`、`hooks.json`、`mcps.json` 和 `components.json`。

```
agent/
├── agent.json
├── model.json
├── prompts/
│   ├── compaction-summary.md
│   └── compaction-handoff.md
├── SYSTEM.d/
├── tools.json
├── hooks.json
├── mcps.json
└── components/
    └── ...
```

`model.json`:

```json
{
  "model": "reasoning-large",
  "options": {
    "maxTokens": 4096,
    "reasoning": {
      "enabled": true,
      "effort": "high",
      "display": "summary"
    },
    "cacheRetention": "ephemeral",
    "timeoutMs": 300000,
    "maxRetries": 2
  },
  "compaction": {
    "enabled": true,
    "model": "summary-small",
    "maxTokens": 2048,
    "reserveTokens": 16384,
    "keepRecentTokens": 20000,
    "promptFiles": {
      "summary": "prompts/compaction-summary.md",
      "handoff": "prompts/compaction-handoff.md"
    },
    "contextWindow": 128000
  }
}
```

Compaction is kernel-owned: the kernel decides when to compact, calls Provider
Gateway with the configured summary model, appends a `compaction` event, and
uses a handoff-wrapped summary + recent messages for future provider context.
The summary prompt and handoff wrapper have kernel defaults; `promptFiles`
optionally overrides them with files relative to the agent profile root.
Compaction triggering is based on the main model context window:
`currentContextTokens > contextWindow - reserveTokens`. `contextWindow` is read
from Provider Gateway model metadata when available, with the profile value as a
fallback.

全局 provider gateway 启动配置位于 `~/.relay/config.json`：

```json
{
  "providerGateway": {
    "type": "stdio",
    "command": "relay-provider-gateway",
    "args": ["serve", "--stdio"],
    "timeoutSec": 600,
    "maxAttempts": 3,
    "baseDelayMs": 200
  }
}
```

Provider Gateway 自身的模型别名、渠道、driver 与凭据配置见
`provider-gateway/README.md`。

effective profile 根目录的 `tools.json`:

```json
{
  "toolRuntimes": {
    "pty": {
      "type": "resident-jsonl",
      "command": "./run-pty",
      "args": [],
      "env": {},
      "tools": {
        "pty_exec": {
          "description": "Execute a command in a PTY session.",
          "parameters": {"type": "object"}
        }
      }
    }
  }
}
```

effective profile 根目录的 `hooks.json`:

```json
{
  "hooks": {
    "PreToolUse": {
      "checkShell": {
        "type": "stdio",
        "command": "./check-shell",
        "matcher": "pty_exec",
        "timeoutSec": 30,
        "onFail": "block"
      }
    }
  }
}
```

effective profile 根目录的 `mcps.json` follows Claude Code's MCP shape:

```json
{
  "mcpServers": {
    "figma": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "figma-developer-mcp", "--stdio"],
      "env": {
        "FIGMA_API_KEY": "${FIGMA_API_KEY}"
      }
    }
  }
}
```

`skills/<name>/SKILL.md` 可以携带轻量 frontmatter：

```md
---
name: my-skill
description: Does something useful
---

# Usage
...
```

Skill 存储在集中 store 中，由 profile 通过 `skills` 声明引用。Skill 目录可以包含
图片、参考资料或可执行程序。materialization 不复制 skill 目录，只生成
`registry/skills.json`，并在最终 `system.md` 末尾追加可用 skill 列表：

```xml
<available_skills>
  <skill>
    <name>my-skill</name>
    <description>Does something useful</description>
    <location>/path/to/SKILL.md</location>
  </skill>
</available_skills>
```

### 核心抽象

- **ProviderProtocol** — LLM provider 的依赖反转边界。实现：`GatewayProvider`（长驻 stdio JSONL 调用全局 Provider Gateway）
- **EgressSink** — 输出汇聚接口，三种实现：`TextEgressSink`（纯文本）、`StreamJsonEgressSink`（每行 JSON）、`JsonBufferEgressSink`（缓冲 JSON 数组）
- **SessionToolRegistry** — 工具发现、校验、长驻运行时生命周期管理
- **TurnRunner** — 单次 turn 循环：提交上下文 → provider 调用 → 工具执行 → 上下文更新 → exit/continue

### IPC 契约

| 接口 | 传输 | 格式 | 方向 |
|---|---|---|---|
| Kernel ↔ Provider | stdin/stdout | JSONL | Kernel 调用 Provider |
| Kernel ↔ Tool Runtime | 继承 fd (`RELAY_TOOL_RUNTIME_FD`) | JSONL（调用帧 → 事件序列） | 双向 |
| Kernel → Interface/UI | 文件观测 | `session/` 目录树 | UI 只读 |

### 会话布局

```
~/.relay/sessions/<session-id>/
├── session.json                       # 版本、会话 ID、effectiveProfileHash
├── events.jsonl                       # 会话事件真源
├── kernel.log                         # kernel 日志
├── kernel/                            # 兼容/诊断数据
│   ├── provider-stream.jsonl
│   └── provider.err.log
├── private/<component>/
│   └── tools/<runtime>/               # component 私有运行时存储
└── shared/
```

`events.jsonl` is append-only and tree-shaped. Conversation entries use
`parentId` as the branch edge. Rewind/navigation appends a `leaf` entry that
moves the active leaf without deleting history; future provider context is built
only from the active branch path. In-session branches are created by rewinding
to an earlier user message and submitting new input. `fork` creates a separate
session and is not part of the source session tree.

## 开发

```bash
# 运行测试
go test ./...

# 构建 CLI 与 kernel
go build -o relay ./cmd/relay/
go build -o relay-kernel ./cmd/relay-kernel/
```

## 容器镜像

`Dockerfile` 构建的是 relay 运行时镜像。镜像包含 CLI 与 kernel 二进制；
agent profile、provider 脚本、LLM 凭据和项目文件系统由部署平台挂载或注入。

```bash
docker build -t relay-go:local .
docker run --rm -e RELAY_HOME=/relay-home relay-go:local --agent minimal --mode print "hello"
```

## 设计原则

- **零外部依赖** — 仅使用 Go 标准库
- **轨迹是真源** — 会话恢复、上下文投影、fork 都从事件日志与 metadata 推导
- **边界清晰** — provider/tool/hook 通过 JSONL IPC 接入，内核不解释外部协议细节
- **CLI 是 caller** — `relay` 拉起 `relay-kernel` 子进程并通过 ingress/egress JSONL 帧驱动
