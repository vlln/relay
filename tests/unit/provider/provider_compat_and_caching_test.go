package provider_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"relay/ext/provider"
	"relay/internal/profile"
	"relay/internal/trace"
	"relay/pkg/relay"
)

func boolPtr(v bool) *bool    { return &v }
func floatPtr(v float64) *float64 { return &v }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func sseHTTPResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestAnthropicPromptCachingBreakpointsAndToolGating(t *testing.T) {
	runCase := func(t *testing.T, compat *provider.CompatConfig) (map[string]any, provider.ActionResult) {
		t.Helper()
		var captured map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &captured)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":80,\"cache_creation_input_tokens\":20}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
		defer srv.Close()

		c := provider.NewClientWithTransport(provider.TransportConfig{
			Protocol: provider.ProtocolAnthropic,
			BaseURL:  srv.URL,
			Compat:   compat,
		})
		res, err := c.Stream(context.Background(), trace.ModelRequest{
			Model:  "claude-sonnet-4-5",
			System: "You are helpful.",
			Tools: []profile.ToolDeclaration{
				{Name: "read", Description: "read file", Parameters: map[string]any{"type": "object"}},
				{Name: "write", Description: "write file", Parameters: map[string]any{"type": "object"}},
			},
			Messages: []trace.ModelMessage{
				{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "first"}}},
				{Role: "assistant", Content: []trace.Block{{Type: trace.BlockText, Text: "reply"}}},
				{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "second"}}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		return captured, res
	}

	t.Run("default_enables_all_three_breakpoints", func(t *testing.T) {
		body, res := runCase(t, nil)
		sysBlocks, ok := body["system"].([]any)
		if !ok || len(sysBlocks) != 1 || sysBlocks[0].(map[string]any)["cache_control"] == nil {
			t.Fatalf("expected system block array with cache_control, got %#v", body["system"])
		}
		tools := body["tools"].([]any)
		if tools[0].(map[string]any)["cache_control"] != nil {
			t.Fatalf("expected only last tool to have cache_control, got first tool=%#v", tools[0])
		}
		if tools[1].(map[string]any)["cache_control"] == nil {
			t.Fatalf("expected last tool to have cache_control, got %#v", tools[1])
		}
		msgs := body["messages"].([]any)
		lastUser := msgs[2].(map[string]any)["content"].([]any)
		if lastUser[0].(map[string]any)["cache_control"] == nil {
			t.Fatalf("expected last user block to have cache_control, got %#v", lastUser[0])
		}
		if res.Usage == nil || res.Usage.CacheRead != 80 || res.Usage.CacheWrite != 20 {
			t.Fatalf("expected CacheRead=80 CacheWrite=20, got %+v", res.Usage)
		}
	})

	t.Run("tool_cache_control_disabled_keeps_system_and_user_breakpoints", func(t *testing.T) {
		body, _ := runCase(t, &provider.CompatConfig{SupportsCacheControlOnTools: boolPtr(false)})
		sysBlocks := body["system"].([]any)
		if sysBlocks[0].(map[string]any)["cache_control"] == nil {
			t.Fatalf("expected system cache_control to remain enabled")
		}
		tools := body["tools"].([]any)
		if tools[1].(map[string]any)["cache_control"] != nil {
			t.Fatalf("expected tool cache_control to be omitted when SupportsCacheControlOnTools=false")
		}
		msgs := body["messages"].([]any)
		lastUser := msgs[2].(map[string]any)["content"].([]any)
		if lastUser[0].(map[string]any)["cache_control"] == nil {
			t.Fatalf("expected last user cache_control to remain enabled")
		}
	})

	t.Run("prompt_caching_disabled_omits_all_breakpoints", func(t *testing.T) {
		body, _ := runCase(t, &provider.CompatConfig{PromptCaching: boolPtr(false)})
		if _, ok := body["system"].(string); !ok {
			t.Fatalf("expected plain string system when prompt_caching=false, got %#v", body["system"])
		}
		tools := body["tools"].([]any)
		if tools[1].(map[string]any)["cache_control"] != nil {
			t.Fatalf("expected no tool cache_control when prompt_caching=false")
		}
	})
}

func TestAnthropicThinkingOmitsTemperatureAndNormalizesToolIDs(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_json","stop_reason":"end_turn","content":[{"type":"thinking","thinking":"hmm","signature":"sig_1"},{"type":"text","text":"done"}],"usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":6}}`)
	}))
	defer srv.Close()

	dirtyID := "call_abc|item_" + strings.Repeat("x", 70)
	c := provider.NewClientWithTransport(provider.TransportConfig{
		Protocol: provider.ProtocolAnthropic,
		BaseURL:  srv.URL,
	})
	res, err := c.Stream(context.Background(), trace.ModelRequest{
		Model: "claude-sonnet-4-5",
		Options: profile.Options{
			MaxTokens:   4096,
			Temperature: floatPtr(0.7),
			Reasoning:   &profile.ReasoningOptions{Enabled: true, BudgetTokens: 2048},
		},
		Messages: []trace.ModelMessage{
			{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "go"}}},
			{Role: "assistant", Content: []trace.Block{{Type: trace.BlockToolUse, ID: dirtyID, Name: "read", Input: map[string]any{"p": "a"}}}},
			{Role: "user", Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: dirtyID, Content: "hello"}}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if _, hasTemp := captured["temperature"]; hasTemp {
		t.Fatalf("expected temperature to be omitted when thinking is enabled, got %#v", captured["temperature"])
	}
	msgs := captured["messages"].([]any)
	tuID := msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)["id"].(string)
	trID := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)["tool_use_id"].(string)
	if tuID != trID || len(tuID) > 64 || strings.Contains(tuID, "|") {
		t.Fatalf("expected matching sanitized <=64 Anthropic tool IDs, got tool_use=%q tool_result=%q", tuID, trID)
	}
	if len(res.Content) != 2 || res.Content[0].Type != trace.BlockThinking || res.Content[0].Opaque["signature"] != "sig_1" || res.Content[1].Text != "done" {
		t.Fatalf("unexpected non-streaming JSON fallback result: %+v", res.Content)
	}
	if res.Usage == nil || res.Usage.CacheRead != 6 {
		t.Fatalf("expected CacheRead=6 from JSON fallback, got %+v", res.Usage)
	}
}

func TestOpenAICompatKnobsAndCacheTokenAccounting(t *testing.T) {
	t.Run("openai_reasoning_defaults_and_prompt_cache_key", func(t *testing.T) {
		var captured map[string]any
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &captured)
			return sseHTTPResponse(
				"data: {\"id\":\"chatcmpl_1\",\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: {\"id\":\"chatcmpl_1\",\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20,\"total_tokens\":120,\"prompt_tokens_details\":{\"cached_tokens\":64,\"cache_write_tokens\":12}}}\n\n" +
					"data: [DONE]\n\n",
			), nil
		})
		c := provider.NewClientWithTransport(provider.TransportConfig{
			Protocol: provider.ProtocolOpenAIChat,
			BaseURL:  "https://api.openai.com/v1",
		}, provider.WithTransport(rt), provider.WithPromptCacheKey("sess-42"))

		res, err := c.Stream(context.Background(), trace.ModelRequest{
			Model:   "o3-mini",
			System:  "sys",
			Options: profile.Options{MaxTokens: 512, Reasoning: &profile.ReasoningOptions{Effort: "high"}},
			Messages: []trace.ModelMessage{
				{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hello"}}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		msgs := captured["messages"].([]any)
		if msgs[0].(map[string]any)["role"] != "developer" {
			t.Fatalf("expected developer role for o3-mini on api.openai.com, got %#v", msgs[0])
		}
		if captured["max_completion_tokens"] != float64(512) || captured["max_tokens"] != nil {
			t.Fatalf("expected max_completion_tokens=512, got %#v / %#v", captured["max_completion_tokens"], captured["max_tokens"])
		}
		if captured["prompt_cache_key"] != "sess-42" {
			t.Fatalf("expected prompt_cache_key=sess-42, got %#v", captured["prompt_cache_key"])
		}
		if res.Usage == nil || res.Usage.CacheRead != 64 || res.Usage.CacheWrite != 12 {
			t.Fatalf("expected CacheRead=64 CacheWrite=12, got %+v", res.Usage)
		}
	})

	t.Run("deepseek_reasoning_content_replay_and_cache_hit", func(t *testing.T) {
		var captured map[string]any
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &captured)
			return sseHTTPResponse(
				"data: {\"id\":\"ds_1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"think\",\"content\":\"ans\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":10,\"prompt_cache_hit_tokens\":40}}\n\n" +
					"data: [DONE]\n\n",
			), nil
		})
		c := provider.NewClientWithTransport(provider.TransportConfig{
			Protocol: provider.ProtocolOpenAIChat,
			BaseURL:  "https://api.deepseek.com",
		}, provider.WithTransport(rt), provider.WithPromptCacheKey("sess-42"))

		res, err := c.Stream(context.Background(), trace.ModelRequest{
			Model:   "deepseek-reasoner",
			System:  "sys",
			Options: profile.Options{Reasoning: &profile.ReasoningOptions{Enabled: true}},
			Messages: []trace.ModelMessage{
				{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "step 1"}}},
				{Role: "assistant", Content: []trace.Block{
					{Type: trace.BlockThinking, Text: "prior thought"},
					{Type: trace.BlockToolUse, ID: "call_1", Name: "bash", Input: map[string]any{"cmd": "ls"}},
				}},
				{Role: "user", Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "call_1", Content: "err msg", IsError: true}}},
				{Role: "assistant", Content: []trace.Block{
					{Type: trace.BlockToolUse, ID: "call_2", Name: "read", Input: map[string]any{"p": "a"}},
				}},
				{Role: "user", Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "call_2", Content: "ok"}}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if _, hasPCK := captured["prompt_cache_key"]; hasPCK {
			t.Fatalf("expected prompt_cache_key to NOT be sent to DeepSeek unless explicitly configured")
		}
		thinking, ok := captured["thinking"].(map[string]any)
		if !ok || thinking["type"] != "enabled" {
			t.Fatalf("expected DeepSeek thinking={type:enabled}, got %#v", captured["thinking"])
		}
		msgs := captured["messages"].([]any)
		if msgs[2].(map[string]any)["reasoning_content"] != "prior thought" {
			t.Fatalf("expected reasoning_content replayed on assistant turn, got %#v", msgs[2])
		}
		if msgs[3].(map[string]any)["content"] != "[tool error]\nerr msg" {
			t.Fatalf("expected IsError tool result prefixed with [tool error], got %#v", msgs[3])
		}
		if rc, exists := msgs[4].(map[string]any)["reasoning_content"]; !exists || rc != "" {
			t.Fatalf("expected empty reasoning_content on DeepSeek tool-call turn without thinking, got %#v", msgs[4])
		}
		if res.Usage == nil || res.Usage.CacheRead != 40 {
			t.Fatalf("expected CacheRead=40 from prompt_cache_hit_tokens, got %+v", res.Usage)
		}
	})

	t.Run("custom_compat_overrides_and_tool_id_folding", func(t *testing.T) {
		var captured map[string]any
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &captured)
			return sseHTTPResponse(
				"data: {\"id\":\"q_1\",\"choices\":[{\"delta\":{\"reasoning\":\"alt think\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: [DONE]\n\n",
			), nil
		})
		longID := "call_1234567890|item_abcdefghijklmnopqrstuvwxyz1234567890"
		c := provider.NewClientWithTransport(provider.TransportConfig{
			Protocol: provider.ProtocolOpenAIChat,
			BaseURL:  "https://gateway.local/v1",
			Compat: &provider.CompatConfig{
				SupportsUsageInStreaming: boolPtr(false),
				ThinkingFormat:           "qwen",
				MaxTokensField:           "max_completion_tokens",
			},
		}, provider.WithTransport(rt))

		res, err := c.Stream(context.Background(), trace.ModelRequest{
			Model:   "qwen3-coder",
			Options: profile.Options{MaxTokens: 256, Reasoning: &profile.ReasoningOptions{Enabled: true, BudgetTokens: 1024}},
			Messages: []trace.ModelMessage{
				{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "go"}}},
				{Role: "assistant", Content: []trace.Block{{Type: trace.BlockToolUse, ID: longID, Name: "read", Input: map[string]any{}}}},
				{Role: "user", Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: longID, Content: "data"}}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if _, hasSO := captured["stream_options"]; hasSO {
			t.Fatalf("expected stream_options omitted when SupportsUsageInStreaming=false")
		}
		if captured["enable_thinking"] != true || captured["thinking_budget"] != float64(1024) {
			t.Fatalf("expected qwen thinking fields, got enable_thinking=%#v thinking_budget=%#v", captured["enable_thinking"], captured["thinking_budget"])
		}
		msgs := captured["messages"].([]any)
		tcID := msgs[1].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["id"].(string)
		trID := msgs[2].(map[string]any)["tool_call_id"].(string)
		if tcID != trID || len(tcID) > 40 || strings.Contains(tcID, "|") {
			t.Fatalf("expected matching folded <=40 OpenAI tool IDs, got tc=%q tr=%q", tcID, trID)
		}
		if len(res.Content) != 2 || res.Content[0].Type != trace.BlockThinking || res.Content[0].Text != "alt think" {
			t.Fatalf("expected delta.reasoning fallback to populate BlockThinking, got %+v", res.Content)
		}
	})
}

func TestStreamIdleTimeoutWatchdogCancelsStalledStream(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"id\":\"stall_1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	c := provider.NewClientWithTransport(provider.TransportConfig{
		Protocol:            provider.ProtocolOpenAIChat,
		BaseURL:             srv.URL,
		StreamIdleTimeoutMs: 80,
	})
	start := time.Now()
	_, err := c.Stream(context.Background(), trace.ModelRequest{
		Model:    "gpt-4o",
		Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "ping"}}}},
	}, nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected stream idle timeout error")
	}
	var pe *relay.ProviderError
	if !errors.As(err, &pe) || pe.Code != "upstream_error" || !pe.Retryable {
		t.Fatalf("expected retryable upstream_error ProviderError, got %T %v", err, err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected idle watchdog to trigger quickly, took %v", elapsed)
	}
}

func TestGoogleGenAIStreamingAndThoughtSignatureRoundTrip(t *testing.T) {
	urlSafeSig := "AbCdEf0123456789-_+/URL_SAFE_SIG_9876543210-_"
	var requests []map[string]any
	var paths []string
	var apiKeys []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		apiKeys = append(apiKeys, r.Header.Get("x-goog-api-key"))
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		requests = append(requests, req)

		w.Header().Set("Content-Type", "text/event-stream")
		if len(requests) == 1 {
			chunk1 := map[string]any{
				"responseId": "gem_resp_1",
				"candidates": []any{map[string]any{
					"content": map[string]any{
						"role": "model",
						"parts": []any{
							map[string]any{"thought": true, "text": "checking file", "thoughtSignature": urlSafeSig},
							map[string]any{"functionCall": map[string]any{"id": "fc_1", "name": "read", "args": map[string]any{"path": "go.mod"}}, "thoughtSignature": urlSafeSig},
						},
					},
					"finishReason": "STOP",
				}},
				"usageMetadata": map[string]any{
					"promptTokenCount":        200,
					"candidatesTokenCount":    30,
					"thoughtsTokenCount":      15,
					"cachedContentTokenCount": 120,
					"totalTokenCount":         245,
				},
			}
			b, _ := json.Marshal(chunk1)
			fmt.Fprintf(w, "data: %s\n\n", b)
			return
		}
		chunk2 := map[string]any{
			"responseId": "gem_resp_2",
			"candidates": []any{map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": "all set"}},
				},
				"finishReason": "STOP",
			}},
		}
		b, _ := json.Marshal(chunk2)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}))
	defer srv.Close()

	t.Setenv("TEST_GEMINI_KEY", "gk-secret")
	c := provider.NewClientWithTransport(provider.TransportConfig{
		Protocol:  provider.ProtocolGoogleGenAI,
		BaseURL:   srv.URL,
		APIKeyEnv: "TEST_GEMINI_KEY",
	})

	// Turn 1: receive thought + functionCall with URL-safe base64 thoughtSignature
	res1, err := c.Stream(context.Background(), trace.ModelRequest{
		Model:  "gemini-2.5-pro",
		System: "Be concise.",
		Tools:  []profile.ToolDeclaration{{Name: "read", Description: "read file", Parameters: map[string]any{"type": "object"}}},
		Options: profile.Options{
			MaxTokens: 2048,
			Reasoning: &profile.ReasoningOptions{Enabled: true, BudgetTokens: 1024},
		},
		Messages: []trace.ModelMessage{
			{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "inspect go.mod"}}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Turn 1 Stream failed: %v", err)
	}
	if apiKeys[0] != "gk-secret" {
		t.Fatalf("expected x-goog-api-key header, got %q", apiKeys[0])
	}
	if paths[0] != "/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse" {
		t.Fatalf("unexpected Gemini endpoint path: %q", paths[0])
	}
	if res1.Usage == nil || res1.Usage.Input != 200 || res1.Usage.Output != 45 || res1.Usage.CacheRead != 120 {
		t.Fatalf("unexpected Gemini usage: %+v", res1.Usage)
	}
	if len(res1.Content) != 2 || res1.Content[0].Opaque["thought_signature"] != urlSafeSig || res1.Content[1].Opaque["thought_signature"] != urlSafeSig {
		t.Fatalf("expected URL-safe base64 thoughtSignature preserved verbatim, got %+v", res1.Content)
	}

	// Turn 2: replay assistant blocks + tool result and verify thoughtSignature & functionResponse
	res2, err := c.Stream(context.Background(), trace.ModelRequest{
		Model:  "gemini-2.5-pro",
		System: "Be concise.",
		Messages: []trace.ModelMessage{
			{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "inspect go.mod"}}},
			{Role: "assistant", Content: res1.Content},
			{Role: "user", Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "fc_1", Content: "permission denied", IsError: true}}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Turn 2 Stream failed: %v", err)
	}
	if len(res2.Content) != 1 || res2.Content[0].Text != "all set" {
		t.Fatalf("unexpected Turn 2 content: %+v", res2.Content)
	}
	contents := requests[1]["contents"].([]any)
	modelParts := contents[1].(map[string]any)["parts"].([]any)
	fcPart := modelParts[1].(map[string]any)
	if fcPart["thoughtSignature"] != urlSafeSig {
		t.Fatalf("expected Turn 2 functionCall to replay exact thoughtSignature, got %#v", fcPart)
	}
	toolRespPart := contents[2].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)
	if toolRespPart["name"] != "read" {
		t.Fatalf("expected functionResponse.name='read', got %#v", toolRespPart)
	}
	respBody := toolRespPart["response"].(map[string]any)
	if respBody["error"] != "permission denied" {
		t.Fatalf("expected error payload in functionResponse, got %#v", respBody)
	}
	_ = bytes.Buffer{}
}
