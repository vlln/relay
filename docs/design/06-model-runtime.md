---
doc_type: design
title: "模型运行时契约"
---

# 模型运行时契约

推理是 agent 的核心能力,但内核不拥有具体模型。内核只负责把 agent 的中性推理请求投递给一个明确的 HTTP 模型目标,并把响应归一化为 relay 的消息与工具调用事件。

本文定义内核与模型运行时之间的边界:agent 如何选择模型,部署环境如何解析模型别名,内核支持哪些 HTTP 协议,以及哪些复杂度必须留给外部 LLM 网关。

## 1. Kernel 只拥有少量标准协议

模型生态复杂:不同服务有不同鉴权、路由、限流、fallback、价格与兼容差异。如果内核承担这些职责,它会退化为一个 provider gateway。relay 明确拒绝这条路。

内核只内置少量稳定的 HTTP LLM 协议适配器:

- `openai-chat` —— OpenAI Chat Completions 兼容协议。
- `openai-responses` —— OpenAI Responses 兼容协议。
- `anthropic-messages` —— Anthropic Messages 兼容协议。

这些协议是内核的模型 I/O 边界。内核可以理解它们的请求、响应、流式事件与工具调用形状,但不内置具体 provider、具体模型目录、账号路由或厂商生态。

复杂协议与复杂授权应由外部 HTTP 网关承接,例如 LiteLLM、OpenRouter、组织自建网关等。对内核而言,这些网关只是一个实现了上述标准协议之一的 HTTP endpoint。

## 2. 中性请求与协议适配

执行循环构造的是中性推理请求:

- 系统提示。
- 对话消息。
- 可用工具。
- 模型 alias 与运行时解析后的目标模型名。
- 行为选项,如 token 上限、采样、推理档位、缓存偏好。

协议适配器负责把这份中性请求转换为目标 HTTP 协议的 payload,再把响应转换回中性内容块、工具调用、用量、停止原因和诊断信息。协议适配器是 kernel 的一部分,但它只覆盖第 1 节列出的少量协议。

请求里的工具定义只承载厂商无关的形状:名字、描述、参数 schema(JSON Schema 形状,字段名 `parameters`)。协议适配器按目标协议翻译为 `tools`、`input_schema` 或其他 wire 字段。

审批不是模型协议概念,而是 `PreToolUse` hook 的一种实现(见 [07-tool](./07-tool.md) 第 5 节)。模型请求不携带审批配置。

模型请求默认不携带会话标识。会话模型不向 HTTP 模型目标泄漏;如某个外部网关需要 session-aware routing,应通过部署层 endpoint 或 headers 显式承担,而非让 agent profile 依赖它。

## 3. 配置的两层

模型配置分属两个层次:

- **agent 选择什么** —— 在 profile 的 `model.json` 里。agent 声明模型 alias 与行为偏好。这是 agent 定义的一部分。
- **alias 如何兑现** —— 在运行时模型注册表里。部署环境把 alias 解析为一个具体 HTTP 目标:协议、base URL、真实模型名、凭据环境变量、能力与限制。

默认注册表位置是:

```text
$RELAY_HOME/models/registry.json
```

部署方可以用 `RELAY_MODEL_REGISTRY` 指向其他文件。

这一分层使 agent 定义与部署解耦:同一份 agent profile 在不同环境下可以解析到不同真实模型,无需修改 profile。凭据与端点从不进入 agent 定义。

## 4. 运行时模型注册表

注册表是部署级配置,不是 agent profile 的一部分。它把 agent-facing alias 解析为一个 concrete HTTP target:

```json
{
  "models": {
    "reasoning-large": {
      "protocol": "openai-responses",
      "baseURL": "https://api.openai.com/v1",
      "model": "gpt-4.1",
      "apiKeyEnv": "OPENAI_API_KEY",
      "headers": {},
      "timeoutMs": 600000,
      "maxRetries": 0,
      "capabilities": {
        "tools": true,
        "reasoning": true,
        "vision": true,
        "promptCache": false
      },
      "limits": {
        "contextWindow": 1047576,
        "maxOutputTokens": 32768
      },
      "compat": {}
    }
  }
}
```

注册表有意保持一层映射:

- 一个 alias 解析为一个 HTTP target。
- 不定义 endpoint pool。
- 不定义多 route。
- 不定义跨 endpoint fallback。
- 不定义 provider plugin。
- 不内置具体模型 catalog。

如果多个 endpoint 可提供同一个模型,部署方应在外部 LLM 网关中处理路由,并让 registry 指向该网关的一个稳定 endpoint。内核不做模型路由。

`apiKeyEnv` 引用环境变量名,不保存 secret 值。`headers` 用于非 secret 的固定 header 或部署方明确允许进入配置的 header;敏感值应通过环境变量或外部网关处理。

## 5. 能力与限制

标准模型列表接口只能用于可用性发现,不能作为完整能力契约。OpenAI-compatible `/v1/models` 与 Anthropic Models API 通常能列出 model id,但不能可靠给出工具、reasoning、vision、prompt cache、context window、max output tokens、兼容差异或价格。

因此,内核以 registry 中的 `capabilities` 与 `limits` 作为部署方声明的运行时契约:

- `capabilities.tools` 控制是否可向模型暴露工具。
- `capabilities.reasoning` 控制 reasoning 选项是否可映射。
- `capabilities.vision` 控制图像输入是否允许进入请求。
- `capabilities.promptCache` 控制缓存偏好是否可映射。
- `limits.contextWindow` 用于上下文预算与压缩判定。
- `limits.maxOutputTokens` 用于输出上限校验与默认值。

缺省能力应保守处理:不知道就不假定支持。缺少上下文窗口等内核运行必需信息时,应在初始化阶段报错,而不是运行中猜测。

## 6. HTTP 调用形态

模型调用是内核发起的 HTTP 请求,不是 IPC 子进程调用。内核不启动 provider 进程,不维护 provider stdio 通道,也不通过 JSONL 向 provider gateway 发送大帧。

每个协议适配器负责:

- 构造 HTTP request。
- 注入鉴权与 headers。
- 处理 HTTP status 与协议级错误。
- 解析非流式响应或 SSE 流。
- 归一化文本、推理内容、工具调用、用量、停止原因与诊断信息。

`maxRetries` 只表示对同一个 HTTP target 的基础请求重试,不表示切换 endpoint。跨 provider fallback、key pool、熔断、配额与负载均衡属于外部 LLM 网关职责。

## 7. 流式与可靠性

响应可以流式交付,使 agent 的输出可被增量观测,而非等待整段完成。内核把流式事件转发给输出侧,同时将其归整为轨迹中的最终消息。

推理调用可能失败或超时。内核按配置处理同一 HTTP target 内的超时与有限重试,但不掩盖最终失败:一次失败的推理作为带错误标记的事件进入轨迹,交由后续推理或上层决定如何应对。

## 8. 边界归属

模型协议适配属于 kernel,但 provider 生态不属于 kernel。

kernel 拥有的是三种标准 HTTP 协议的最小适配层;部署环境拥有模型 alias 到 HTTP target 的注册表;复杂 provider 能力属于外部 LLM 网关。这个边界使 kernel 既能直接可靠地调用模型,又不会重新长成一个 provider gateway。
