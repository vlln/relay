---
doc_type: contract
title: "events.jsonl 事件契约"
status: superseded
---

> **SUPERSEDED**：本契约描述的 events.jsonl 存储模型已被 [ADR-0002 会话存储模型 v2（多分支目录）](../adr/0002-storage-multibranch.md) 取代（accepted 2026-07-28，BL-0001）。本文保留作历史参考；新契约以 ADR-0002 与 [AC-0002](../ac/0002-session-storage-v2.md) 为准。

# events.jsonl 事件契约

本文档是 `events.jsonl` 的完整字段级契约，定义了会话事件轨迹中每种事件类型的 JSON 结构、必填/可选字段及语义。所有事件类型的常量定义在 `internal/contracts/types.go`，读写实现位于 `internal/storage/eventlog.go`。

## 1. 文件格式

- **格式**：JSONL（每行一个完整的 JSON 对象），行尾 `\n`。
- **写入模式**：只追加（append-only），每条记录写入后 `fsync`。
- **编码**：UTF-8。
- **首行**：始终为会话头（session header），定义会话元信息。

## 2. 共同字段

所有事件条目（除首行会话头外）均包含以下共同字段：

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `type` | string | 是 | 事件类型，取值见第 3–10 节 |
| `id` | string | 是 | 8 位十六进制随机标识，全局唯一 |
| `parentId` | string\|null | 是 | 父事件 id，根事件为 `null` |
| `timestamp` | string | 是 | UTC 时间戳，RFC 3339 纳秒精度 (`2006-01-02T15:04:05.999999999Z07:00`) |

## 3. 会话头（session）

始终为 `events.jsonl` 的第一行，无 `parentId`。

```json
{
  "type": "session",
  "version": 1,
  "id": "<session-uuid>",
  "timestamp": "2026-06-30T07:58:48.713Z",
  "cwd": "/home/user/project",
  "parentSession": "<parent-session-id>",
  "forkedFromEntryId": "<forked-entry-id>"
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `type` | string | 是 | 固定值 `"session"` |
| `version` | int | 是 | 布局版本，当前为 `1` |
| `id` | string | 是 | 会话 UUID |
| `timestamp` | string | 是 | 会话创建时刻 |
| `cwd` | string | 是 | 会话初始工作目录 |
| `parentSession` | string | 否 | 派生来源会话 id（fork 时写入） |
| `forkedFromEntryId` | string | 否 | fork 来源条目 id（fork 时写入） |

## 4. 消息（message）

对话消息，是事件树的主体。`message` 承载 `role`、`content` 及可选的模型元数据。

### 4.1 用户消息

```json
{
  "type": "message",
  "id": "a1b2c3d4",
  "parentId": "e5f6g7h8",
  "timestamp": "2026-06-30T07:58:48.713Z",
  "message": {
    "role": "user",
    "content": "hello"
  }
}
```

用户消息的 `content` 可以是纯文本字符串，也可以是 content block 数组（如工具结果）。

#### 工具结果（user 角色，数组形式）

```json
{
  "type": "message",
  "id": "a1b2c3d4",
  "parentId": "e5f6g7h8",
  "timestamp": "2026-06-30T07:58:48.713Z",
  "message": {
    "role": "user",
    "content": [
      {
        "type": "tool_result",
        "tool_use_id": "tc_abc123",
        "content": "result text",
        "is_error": false
      }
    ]
  }
}
```

### 4.2 助手消息

```json
{
  "type": "message",
  "id": "a1b2c3d4",
  "parentId": "e5f6g7h8",
  "timestamp": "2026-06-30T07:58:48.713Z",
  "message": {
    "role": "assistant",
    "content": [
      {"type": "text", "text": "Let me read that file."},
      {
        "type": "tool_use",
        "id": "tc_abc123",
        "name": "read_file",
        "input": {"path": "main.go"}
      }
    ],
    "model": "claude-sonnet-4-6",
    "usage": {
      "input": 50,
      "output": 30,
      "cacheRead": 12,
      "totalTokens": 92
    },
    "stopReason": "tool_use",
    "responseId": "resp_abc456",
    "cacheUsage": {"cached_tokens": 12},
    "diagnostics": {"system_fingerprint": "fp_xyz"}
  }
}
```

### 4.3 消息字段

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `message.role` | string | 是 | 消息角色：`"user"` 或 `"assistant"` |
| `message.content` | string\|array | 是 | 纯文本字符串，或 content block 数组 |
| `message.model` | string | 否 | 生成此消息的模型名（仅 assistant） |
| `message.usage` | object | 否 | 令牌用量（仅 assistant，见第 11 节） |
| `message.stopReason` | string | 否 | 停止原因：`"end_turn"`、`"tool_use"`、`"max_tokens"`、`"aborted"`、`"blocked"` 等 |
| `message.responseId` | string | 否 | 模型响应 id（仅 assistant） |
| `message.cacheUsage` | object | 否 | 缓存用量详情（仅 assistant） |
| `message.diagnostics` | object | 否 | 诊断信息（仅 assistant） |

## 5. 内容块（Content Block）

消息 `content` 为数组时，每项为以下四种类型之一。

### 5.1 文本块

```json
{"type": "text", "text": "hello world"}
```

### 5.2 工具调用块

```json
{
  "type": "tool_use",
  "id": "tc_abc123",
  "name": "read_file",
  "input": {"path": "main.go"}
}
```

### 5.3 工具结果块

```json
{
  "type": "tool_result",
  "tool_use_id": "tc_abc123",
  "content": "result text",
  "is_error": false
}
```

### 5.4 推理块

```json
{"type": "thinking", "text": "Let me analyze..."}
```

## 6. 压缩（compaction）

压缩摘要事件，记录上下文压缩的结果。

```json
{
  "type": "compaction",
  "id": "a1b2c3d4",
  "parentId": "e5f6g7h8",
  "timestamp": "2026-06-30T07:58:48.713Z",
  "summary": "The user asked about...",
  "firstKeptEntryId": "a1b2c3d4",
  "tokensBefore": 12000,
  "messageCountBefore": 45,
  "model": "claude-sonnet-4-6",
  "details": {
    "handoffTemplate": "<summary>...</summary>"
  }
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `summary` | string | 是 | 压缩摘要文本 |
| `firstKeptEntryId` | string | 是 | 压缩后保留的首条消息 entry id |
| `tokensBefore` | int | 是 | 压缩前的令牌数 |
| `messageCountBefore` | int | 是 | 压缩前的消息数 |
| `model` | string | 否 | 执行压缩的模型名 |
| `details` | object | 否 | 额外详情，可含 `handoffTemplate` |

## 7. 活跃叶（leaf）

活跃叶指针事件，记录活跃分支的末端切换。

```json
{
  "type": "leaf",
  "id": "a1b2c3d4",
  "parentId": "e5f6g7h8",
  "timestamp": "2026-06-30T07:58:48.713Z",
  "targetId": "a1b2c3d4"
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `targetId` | string\|null | 是 | 目标事件 id，`null` 时表示叶指向自身 parent |

`leaf` 事件的 `parentId` 指向触发此切换的事件；`targetId` 指向新的活跃叶。事件树中 `leaf` 的父节点为其 `targetId`（见 `treeParentID` 逻辑）。

## 8. 分支摘要（branch_summary）

分支摘要事件，离开旧分支时记录。

```json
{
  "type": "branch_summary",
  "id": "a1b2c3d4",
  "parentId": "e5f6g7h8",
  "timestamp": "2026-06-30T07:58:48.713Z",
  "summary": "Explored alternative approach...",
  "fromId": "a1b2c3d4",
  "details": {}
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `summary` | string | 是 | 分支摘要文本 |
| `fromId` | string | 是 | 分支来源 entry id |
| `details` | object | 否 | 额外详情 |

## 9. 模型变更（model_change）

模型切换事件。

```json
{
  "type": "model_change",
  "id": "a1b2c3d4",
  "parentId": "e5f6g7h8",
  "timestamp": "2026-06-30T07:58:48.713Z",
  "model": "claude-sonnet-4-6",
  "contextWindow": 200000
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `model` | string | 是 | 新模型名 |
| `contextWindow` | int | 否 | 新模型的上下文窗口大小 |

## 10. 模型选项变更（model_options_change）

模型选项变更事件。

```json
{
  "type": "model_options_change",
  "id": "a1b2c3d4",
  "parentId": "e5f6g7h8",
  "timestamp": "2026-06-30T07:58:48.713Z",
  "options": {
    "maxTokens": 4096,
    "sampling": {
      "temperature": 0.7,
      "topP": 0.9,
      "stopSequences": ["\n\nHuman:"]
    },
    "reasoning": {
      "enabled": true,
      "effort": "medium",
      "budgetTokens": 16000,
      "display": "auto"
    },
    "cacheRetention": "session",
    "timeoutMs": 30000,
    "maxRetries": 3,
    "toolChoice": {},
    "responseFormat": {}
  }
}
```

`options` 对象中的字段均为可选，非零值才写入。字段含义与 `contracts.ModelOptions` 一致：

| 字段 | 类型 | 说明 |
|------|------|------|
| `maxTokens` | int | 最大输出令牌数 |
| `sampling.temperature` | float | 采样温度 |
| `sampling.topP` | float | Nucleus 采样阈值 |
| `sampling.stopSequences` | []string | 停止序列 |
| `reasoning.enabled` | bool | 是否启用推理 |
| `reasoning.effort` | string | 推理力度 |
| `reasoning.budgetTokens` | int | 推理令牌预算 |
| `reasoning.display` | string | 推理显示模式 |
| `cacheRetention` | string | 缓存保留策略 |
| `timeoutMs` | int | 超时（毫秒） |
| `maxRetries` | int | 最大重试次数 |
| `toolChoice` | object | 工具选择策略 |
| `responseFormat` | object | 响应格式约束 |

## 11. 会话信息（session_info）

会话元信息变更事件。

```json
{
  "type": "session_info",
  "id": "a1b2c3d4",
  "parentId": "e5f6g7h8",
  "timestamp": "2026-06-30T07:58:48.713Z",
  "name": "my-session"
}
```

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `name` | string | 否 | 会话名称 |

## 12. Usage 结构

`message.usage` 对象在 assistant 消息中出现：

```json
{
  "input": 50,
  "output": 30,
  "cacheRead": 12,
  "cacheWrite": 0,
  "totalTokens": 92,
  "cost": {}
}
```

| 字段 | 类型 | 说明 |
|------|------|------|
| `input` | int | 输入令牌数 |
| `output` | int | 输出令牌数 |
| `cacheRead` | int | 缓存读取令牌数 |
| `cacheWrite` | int | 缓存写入令牌数 |
| `totalTokens` | int | 总令牌数 |
| `cost` | object | 成本信息 |

## 13. 不变量

会话运行始终维持：

- 轨迹只追加，既有事件不改写、不删除。
- 首行始终为 `type: "session"` 的会话头。
- 每个事件（除会话头外）的 `parentId` 指向已存在的事件或为 `null`。
- 会话头无 `parentId`。
- 任一时刻活跃叶唯一，由最近一条 `leaf` 事件的 `targetId` 确定；无 `leaf` 事件时，活跃叶为最后一条非 `leaf` 事件的 `id`。
- 任意时刻的状态可从活跃路径投影完整重建。