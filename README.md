# relay-go

AgentOS 单代理内核的 Go 实现。零外部依赖，单二进制部署。

## 快速开始

```bash
# 构建
cd ~/Project/relay-go
go build -o relay-kernel ./cmd/relay-kernel/

# 单轮调用（需要已存在的 agent profile）
./relay-kernel --agent minimal -p "hello world"

# 流式 JSON 输出
./relay-kernel --agent minimal -p "hello" --output-format stream-json

# 长驻 worker 模式
echo "hello" | ./relay-kernel --agent minimal

# 会话恢复
./relay-kernel --session-id my-session --agent minimal -p "continue"
```

## 环境变量

| 变量 | 用途 |
|---|---|
| `RELAY_HOME` | relay 根目录，默认 `~/.relay` |
| `RELAY_SESSION_ID` | 用于 refresh/re-exec 恢复的会话 ID |

## 项目结构

```
relay-go/
├── cmd/relay-kernel/main.go          # CLI 入口
└── internal/
    ├── contracts/                     # 数据类型、Protocol 接口、异常层级
    ├── storage/                       # 原子 fsync 写入、追加式 JSONL 存储
    ├── ipc/                           # JSONL 帧通道、子进程调用器、长驻进程监管
    ├── runtime/                       # 前台进程追踪、SIGINT 路由、EgressSink 实现
    ├── lifecycle/                     # refresh 流程的 re-exec
    ├── profile/                       # Agent profile 加载、继承链、哈希缓存
    ├── provider/                      # Provider Gateway client（重试、NDJSON 流式）
    └── session/                       # Workspace、上下文状态、工具注册、Hook、编排器、引擎
```

## 架构

内核是薄调度层：注册工具 schema、分派调用，但不解释工具参数或结果。`pty_exec`、`pty_wait` 等只是 profile 定义的工具名，不是内核原语。

### Agent Profile

Agent profile 定义模型别名、系统提示、skills 与 components。真实 API 渠道、key、endpoint 和协议映射由全局 Provider Gateway 管理。
Kernel 会在启动 session 时把 profile materialize 为 effective profile：按文件名排序读取 `SYSTEM.d` 片段、编译为单个 `system.md`，并复制 `model.json`、`prompts/` 与 component 声明。继承链中的 components 按 `components/<name>` 合并；同名 component 由子 profile 整体覆盖。

```
agent/
├── agent.json
├── model.json
├── prompts/
│   ├── compaction-summary.md
│   └── compaction-handoff.md
├── SYSTEM.d/
├── skills/
│   └── my-skill/
│       └── SKILL.md
└── components/
    ├── pty/
    │   └── tools.json
    ├── safety/
    │   └── hooks.json
    └── figma/
        └── mcps.json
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
    "sessionId": "agent-session",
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

`components/<name>/tools.json`:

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
          "parameters": {"type": "object"},
          "approval": "always"
        }
      }
    }
  }
}
```

`components/<name>/hooks.json`:

```json
{
  "hooks": {
    "pre_provider": {
      "redactSecrets": {
        "type": "stdio",
        "command": "./redact-secrets",
        "timeoutSec": 30,
        "onFail": "block"
      }
    }
  }
}
```

`components/<name>/mcps.json` follows Claude Code's MCP shape:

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

Skill 目录可以包含图片、参考资料或可执行程序。materialization 不复制 skill 目录，只生成 `registry/skills.json`，并在最终 `system.md` 末尾追加可用 skill 列表：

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

- **ProviderProtocol** — LLM provider 的依赖反转边界。实现：`GatewayProvider`（调用全局 Provider Gateway，stdin/stdout NDJSON 通信）
- **EgressSink** — 输出汇聚接口，三种实现：`TextEgressSink`（纯文本）、`StreamJsonEgressSink`（每行 JSON）、`JsonBufferEgressSink`（缓冲 JSON 数组）
- **SessionToolRegistry** — 工具发现、校验、长驻运行时生命周期管理
- **TurnOrchestrator** — 单次 turn 循环：提交上下文 → provider 调用 → 工具执行 → 上下文更新 → refresh/exit/continue

### IPC 契约

| 接口 | 传输 | 格式 | 方向 |
|---|---|---|---|
| Kernel ↔ Provider | stdin/stdout | JSON 请求 → NDJSON 事件流 | Kernel 调用 Provider |
| Kernel ↔ Tool Runtime | 继承 fd (`RELAY_TOOL_RUNTIME_FD`) | JSONL（调用帧 → 事件序列） | 双向 |
| Kernel → Interface/UI | 文件观测 | `session/` 目录树 | UI 只读 |

### 会话布局

```
~/.relay/sessions/<session-id>/
├── profile → <effective-profile>/     # 符号链接
├── kernel/
│   ├── kernel.log
│   ├── events.jsonl                   # 会话事件真源
│   └── session-layout.json            # {"version": 2}
├── provider/
│   └── stream.jsonl                   # provider 诊断流
└── tools/<runtime>/
    ├── kernel/{history,stream}.jsonl  # 内核拥有的诊断
    └── runtime/                       # 运行时私有存储
```

`events.jsonl` is append-only and tree-shaped. Conversation entries use
`parentId` as the branch edge. Rewind/navigation appends a `leaf` entry that
moves the active leaf without deleting history; future provider context is built
only from the active branch path. In-session branches are created by rewinding
to an earlier user message and submitting new input. `fork` creates a separate
session and is not part of the source session tree.

## 开发

```bash
# 运行 kernel 与 Provider Gateway 所有测试
make test

# 静态分析两个 Go module
make vet

# 构建 kernel 与 Provider Gateway
make build

# 只构建 kernel
make kernel-build

# 只构建 Provider Gateway
make gateway-build

# 构建并验证 kernel 与 Provider Gateway 容器镜像
make verify-container-build
```

## 容器镜像

`Dockerfile` 构建的是 relay-kernel 运行时镜像。镜像只包含内核二进制；
agent profile、provider 脚本、LLM 凭据、worker/HPC 凭据和项目文件系统都由
部署平台挂载或注入。

```bash
docker build -t relay-go:local .
docker run --rm -e RELAY_HOME=/relay-home relay-go:local --agent minimal -p "hello"
```

`make verify-container-build` 会构建 kernel 与 Provider Gateway 镜像，并验证
镜像内二进制能启动。该 smoke 不调用真实 provider，因此适合 CI。发布流程复用
已构建 kernel 镜像时可以设置
`SKIP_BUILD=1 IMAGE_TAG=<tag> make verify-kernel-container-build`。

`.github/workflows/release-image.yml` 会在版本 tag（例如 `v0.1.0`）或手动
dispatch 时发布两个镜像到：

```text
ghcr.io/<owner>/relay-go
ghcr.io/<owner>/relay-provider-gateway
```

release workflow 会分别构建 kernel 与 Provider Gateway 镜像，使用 Trivy
阻断 HIGH/CRITICAL 漏洞，并 smoke 对应镜像；通过后才推送镜像。推送时会随
镜像发布 BuildKit SBOM 和 provenance attestation，并使用 GitHub Actions OIDC
进行 Sigstore/cosign keyless 签名。签名会在 release job 内按 pushed digest
验证。

部署已发布镜像前，操作员可以用发布 workflow 的 OIDC 身份验证镜像签名：

```bash
IMAGE_REF=ghcr.io/<owner>/relay-go:<tag> \
SIGNING_REPOSITORY=<owner>/relay-go \
make verify-image-signature

IMAGE_REF=ghcr.io/<owner>/relay-provider-gateway:<tag> \
SIGNING_REPOSITORY=<owner>/relay-go \
make verify-image-signature
```

## 设计原则

- **零外部依赖** — 仅使用 Go 标准库
- **与 Python 参考实现 IPC 兼容** — 相同的 JSONL 帧格式、NDJSON 事件、socketpair 工具监管
- **相同 CLI 接口** — `--agent`、`--session-id`、`-p`、`--output-format`、`--include-partial-messages`
- **Go 风格** — goroutine 替代 async、channel 替代 selector、interface 替代 Protocol 类
