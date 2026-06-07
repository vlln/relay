# Relay Provider Gateway

Provider Gateway is a standalone Go process that hides provider channels from
the relay kernel. The kernel sends one model-facing request over stdio NDJSON;
the gateway resolves that model alias to a provider channel, calls the upstream
API, and emits normalized Anthropic-style streaming events.

## Project Boundary

The gateway is intentionally managed as its own Go module under this directory.
It does not import relay kernel packages and can be tested, built, containerized,
and released from `provider-gateway/` alone.

Owned by the gateway:

- model alias to provider-channel routing
- provider endpoints, API keys, and driver selection
- upstream protocol adapters
- normalized model-facing streaming events

Owned by the relay kernel:

- agent profiles and `model.json`
- system prompt materialization
- tool orchestration
- session storage and UI-facing egress

The kernel should only know how to start the gateway process and which model
alias to request.

## Config

Default path:

```text
~/.relay/provider-gateway/config.json
```

Shape:

```json
{
  "models": {
    "reasoning-large": {
      "routes": [
        {
          "channel": "dashscope-anthropic",
          "providerModel": "deepseek-v4-pro"
        }
      ],
      "defaults": {
        "maxTokens": 4096,
        "reasoning": {
          "enabled": true,
          "effort": "high"
        }
      },
      "contextWindow": 128000,
      "maxOutputTokens": 8192,
      "capabilities": {
        "supportsTools": true,
        "supportsReasoning": true,
        "supportsImages": false,
        "supportsPromptCache": true,
        "supportedReasoningLevels": ["low", "medium", "high"]
      }
    }
  },
  "channels": {
    "dashscope-anthropic": {
      "provider": "dashscope",
      "driver": "anthropic",
      "baseURL": "https://dashscope.aliyuncs.com/apps/anthropic",
      "credentials": {
        "type": "env",
        "name": "DASHSCOPE_API_KEY"
      },
      "defaults": {
        "timeoutSec": 600,
        "maxAttempts": 3,
        "baseDelayMs": 200
      }
    }
  }
}
```

`models` is the public model namespace seen by agents. `contextWindow`,
`maxOutputTokens`, and `capabilities` are model metadata exposed to the kernel
for context budgeting, compaction decisions, and UI/runtime feature gating.
`channels` is the gateway-private provider namespace: endpoint, driver,
credentials, retry, and provider-native model names live there.

Within a channel, `provider` is the real service/account namespace used for
defaults and credential lookup, while `driver` is only the wire protocol
adapter. For example, a DashScope Anthropic-compatible endpoint uses
`"provider": "dashscope"` and `"driver": "anthropic"`.

Credential sources:

- `{"type":"env","name":"DASHSCOPE_API_KEY"}` reads an explicit environment
  variable.
- `{"type":"provider-default"}` reads the provider's conventional environment
  variable, for example `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, or
  `DASHSCOPE_API_KEY`.
- `{"type":"inline","value":"..."}` embeds a credential directly in the
  gateway config and should only be used for local experiments.

The kernel never sees channel credentials. Missing credentials are reported with
the model alias and channel name, for example:

```text
model "reasoning-large" channel "dashscope-anthropic" requires credential env DASHSCOPE_API_KEY
```

The stdio protocol supports:

- `{"type":"generate","request":{...}}`
- `{"type":"model_metadata","model":"reasoning-large"}`

The metadata response is:

```json
{
  "type": "model_metadata",
  "model": "reasoning-large",
  "contextWindow": 128000,
  "maxOutputTokens": 8192,
  "supportsTools": true,
  "supportsReasoning": true,
  "supportsImages": false,
  "supportsPromptCache": true,
  "supportedReasoningLevels": ["low", "medium", "high"]
}
```

Request `options` also support model-facing runtime controls:

```json
{
  "maxTokens": 4096,
  "reasoning": {"enabled": true, "effort": "high", "display": "summary"},
  "cacheRetention": "ephemeral",
  "sessionId": "session-123",
  "timeoutMs": 300000,
  "maxRetries": 2
}
```

Drivers emit provider diagnostics through normalized `message_delta` fields
when available: `response_id`, `cache_usage`, and redacted `diagnostics`. The
kernel persists those as assistant message `responseId`, `cacheUsage`, and
`diagnostics`.

## Drivers

Supported drivers:

| Driver | Upstream shape | Default base URL |
|---|---|---|
| `fake` | local deterministic test driver | n/a |
| `anthropic` | Anthropic Messages API compatible SSE | `https://api.anthropic.com` |
| `openai-chat` | OpenAI Chat Completions compatible SSE | `https://api.openai.com/v1` |
| `openai-responses` | OpenAI Responses API compatible SSE | `https://api.openai.com/v1` |

OpenAI Chat-compatible channel example:

```json
{
  "models": {
    "fast-chat": {
      "routes": [
        {
          "channel": "openai-main",
          "providerModel": "gpt-4.1-mini"
        }
      ],
      "defaults": {
        "maxTokens": 4096
      }
    }
  },
  "channels": {
    "openai-main": {
      "provider": "openai",
      "driver": "openai-chat",
      "baseURL": "https://api.openai.com/v1",
      "credentials": {
        "type": "provider-default"
      }
    }
  }
}
```

`openai-chat` maps OpenAI `reasoning_content` deltas to normalized
`thinking_delta` events and maps streamed `tool_calls` to `tool_use` content
blocks.

OpenAI Responses-compatible channel example:

```json
{
  "models": {
    "responses-chat": {
      "routes": [
        {
          "channel": "openai-responses-main",
          "providerModel": "gpt-4.1"
        }
      ],
      "defaults": {
        "maxTokens": 4096,
        "reasoning": {
          "effort": "medium",
          "display": "summary"
        }
      }
    }
  },
  "channels": {
    "openai-responses-main": {
      "provider": "openai",
      "driver": "openai-responses",
      "baseURL": "https://api.openai.com/v1",
      "credentials": {
        "type": "provider-default"
      }
    }
  }
}
```

`openai-responses` maps `response.output_text.delta`,
`response.reasoning_text.delta`, `response.reasoning_summary_text.delta`, and
streamed function call events to the same normalized event stream used by the
kernel.

## Run

```bash
./scripts/verify-build.sh
./scripts/verify-container-build.sh
go test ./...
go vet ./...
go build -o relay-provider-gateway ./cmd/relay-provider-gateway
./relay-provider-gateway validate-config --config ~/.relay/provider-gateway/config.json
./relay-provider-gateway serve --stdio --config ~/.relay/provider-gateway/config.json
```

## Split-Repo Checklist

When moving this directory to a separate repository, keep these files together:

```text
provider-gateway/
├── .dockerignore
├── Dockerfile
├── README.md
├── cmd/
├── go.mod
├── internal/
└── scripts/
```

After the split, this command should still pass from the new repository root:

```bash
./scripts/verify-build.sh
./scripts/verify-container-build.sh
```
