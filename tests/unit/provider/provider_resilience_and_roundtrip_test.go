package provider_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"relay/ext/compiler"
	"relay/ext/provider"
	"relay/internal/trace"
)

func TestStreamIdleTimeoutResetsOnSlowTrickleChunks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 5; i++ {
			time.Sleep(45 * time.Millisecond)
			fmt.Fprintf(w, "data: {\"id\":\"trickle\",\"choices\":[{\"delta\":{\"content\":\"%d\"}}]}\n\n", i)
			if flusher != nil {
				flusher.Flush()
			}
		}
		fmt.Fprint(w, "data: {\"id\":\"trickle\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	// Total stream time (~225ms) exceeds StreamIdleTimeoutMs (120ms),
	// so this passes ONLY if each incoming chunk resets the idle watchdog.
	c := provider.NewClientWithTransport(provider.TransportConfig{
		Protocol:            provider.ProtocolOpenAIChat,
		BaseURL:             srv.URL,
		StreamIdleTimeoutMs: 120,
	})
	res, err := c.Stream(context.Background(), trace.ModelRequest{
		Model:    "gpt-4o",
		Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "go"}}}},
	}, nil)
	if err != nil {
		t.Fatalf("slow trickle stream falsely timed out: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "01234" {
		t.Fatalf("unexpected trickle content: %+v", res.Content)
	}
}

func TestGoogleGenAINonStreamingJSONArrayAndV1BetaDedup(t *testing.T) {
	var paths []string
	mode := "array"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch mode {
		case "array":
			fmt.Fprint(w, `[{"responseId":"g1","candidates":[{"content":{"role":"model","parts":[{"text":"hel"}]}}]},{"candidates":[{"content":{"role":"model","parts":[{"text":"lo"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"cachedContentTokenCount":4}}]`)
		case "object":
			fmt.Fprint(w, `{"responseId":"g2","candidates":[{"content":{"role":"model","parts":[{"text":"single"}]},"finishReason":"STOP"}]}`)
		case "error":
			fmt.Fprint(w, `{"error":{"code":400,"message":"bad gemini payload"}}`)
		}
	}))
	defer srv.Close()

	c := provider.NewClientWithTransport(provider.TransportConfig{
		Protocol: provider.ProtocolGoogleGenAI,
		BaseURL:  srv.URL + "/v1beta",
	})
	req := trace.ModelRequest{
		Model:    "models/gemini-2.5-pro",
		Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}}},
	}

	res, err := c.Stream(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("JSON array fallback failed: %v", err)
	}
	if paths[0] != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" {
		t.Fatalf("expected deduplicated /v1beta and models/ path, got %q", paths[0])
	}
	if len(res.Content) != 1 || res.Content[0].Text != "hello" || res.Usage == nil || res.Usage.CacheRead != 4 {
		t.Fatalf("unexpected array fallback result: %+v usage=%+v", res.Content, res.Usage)
	}

	mode = "object"
	res2, err := c.Stream(context.Background(), req, nil)
	if err != nil || len(res2.Content) != 1 || res2.Content[0].Text != "single" {
		t.Fatalf("unexpected object fallback: res=%+v err=%v", res2, err)
	}

	mode = "error"
	if _, err := c.Stream(context.Background(), req, nil); err == nil || !strings.Contains(err.Error(), "bad gemini payload") {
		t.Fatalf("expected inline JSON error surfaced, got %v", err)
	}
}

func TestToolIDNormalizationCollisionResistanceAndBounds(t *testing.T) {
	var captured map[string]any
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured)
		return sseHTTPResponse("data: {\"id\":\"id1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"), nil
	})

	prefix := "call_" + strings.Repeat("a", 36)
	id1 := prefix + "|item_1"
	id2 := prefix + "|item_2"

	c := provider.NewClientWithTransport(provider.TransportConfig{
		Protocol: provider.ProtocolOpenAIChat,
		BaseURL:  "https://gateway.local/v1",
	}, provider.WithTransport(rt))

	_, err := c.Stream(context.Background(), trace.ModelRequest{
		Model: "gpt-4o",
		Messages: []trace.ModelMessage{
			{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "go"}}},
			{Role: "assistant", Content: []trace.Block{
				{Type: trace.BlockToolUse, ID: id1, Name: "read", Input: map[string]any{}},
				{Type: trace.BlockToolUse, ID: id2, Name: "read", Input: map[string]any{}},
			}},
			{Role: "user", Content: []trace.Block{
				{Type: trace.BlockToolResult, ToolUseID: id1, Content: "r1"},
				{Type: trace.BlockToolResult, ToolUseID: id2, Content: "r2"},
			}},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	msgs := captured["messages"].([]any)
	tcs := msgs[1].(map[string]any)["tool_calls"].([]any)
	norm1 := tcs[0].(map[string]any)["id"].(string)
	norm2 := tcs[1].(map[string]any)["id"].(string)
	res1 := msgs[2].(map[string]any)["tool_call_id"].(string)
	res2 := msgs[3].(map[string]any)["tool_call_id"].(string)

	if norm1 == norm2 {
		t.Fatalf("shared-prefix oversized tool IDs collided: %q == %q", norm1, norm2)
	}
	if norm1 != res1 || norm2 != res2 {
		t.Fatalf("tool_call_id mismatch between assistant and tool messages: (%q,%q) vs (%q,%q)", norm1, norm2, res1, res2)
	}
	if len(norm1) > 40 || len(norm2) > 40 {
		t.Fatalf("normalized OpenAI tool IDs exceed 40 chars: len=%d,%d", len(norm1), len(norm2))
	}
}

func TestCompilerExtendsCompatMergeRoundTripToProvider(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	baseDir := filepath.Join(t.TempDir(), "base")
	childDir := filepath.Join(t.TempDir(), "child")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseManifest := fmt.Sprintf(`{"version":3,"name":"base","provider":{"protocol":"openai_chat","base_url":%q,"model":"m1","compat":{"max_tokens_field":"max_completion_tokens","supports_developer_role":true}}}`, srv.URL)
	childManifest := fmt.Sprintf(`{"extends":%q,"name":"child","provider":{"compat":{"supports_usage_in_streaming":false}},"options":{"max_tokens":321}}`, baseDir)
	if err := os.WriteFile(filepath.Join(baseDir, "manifest.json"), []byte(baseManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "system.md"), []byte("sys"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childDir, "manifest.json"), []byte(childManifest), 0o644); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(t.TempDir(), "compiled")
	if _, err := compiler.Build(childDir, outDir); err != nil {
		t.Fatalf("compiler.Build: %v", err)
	}
	c, err := provider.NewClientFromProfileDir(outDir)
	if err != nil {
		t.Fatalf("NewClientFromProfileDir: %v", err)
	}
	_, err = c.Stream(context.Background(), trace.ModelRequest{
		Model:    "m1",
		System:   "sys",
		Options:  trace.ModelRequest{}.Options,
		Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasSO := captured["stream_options"]; hasSO {
		t.Fatalf("expected child compat supports_usage_in_streaming=false preserved")
	}
	msgs := captured["messages"].([]any)
	if msgs[0].(map[string]any)["role"] != "developer" {
		t.Fatalf("expected parent compat supports_developer_role=true preserved, got %#v", msgs[0])
	}
}
