# Relay Provider Gateway

Provider Gateway is a standalone Go process that hides provider channels from
the relay kernel. The kernel sends one model-facing request over stdio NDJSON;
the gateway resolves that model alias to a provider channel, calls the upstream
API, and emits normalized Anthropic-style streaming events.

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
      }
    }
  },
  "channels": {
    "dashscope-anthropic": {
      "driver": "anthropic",
      "baseURL": "https://dashscope.aliyuncs.com/apps/anthropic",
      "apiKeyEnv": "RELAY_PROVIDER_API_KEY",
      "defaults": {
        "timeoutSec": 600,
        "maxAttempts": 3,
        "baseDelayMs": 200
      }
    }
  }
}
```

`models` is the public model namespace seen by agents. `channels` is the
gateway-private provider namespace: endpoint, driver, credentials, retry, and
provider-native model names live there.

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
      "driver": "openai-chat",
      "baseURL": "https://api.openai.com/v1",
      "apiKeyEnv": "OPENAI_API_KEY"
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
      "driver": "openai-responses",
      "baseURL": "https://api.openai.com/v1",
      "apiKeyEnv": "OPENAI_API_KEY"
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
