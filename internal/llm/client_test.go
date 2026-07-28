package llm

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"relay/internal/contracts"
	"relay/internal/storage"
)

func TestLoadRegistryValidatesSingleHTTPModelTarget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.json")
	writeRegistry(t, path, map[string]any{
		"models": map[string]any{
			"reasoning-large": map[string]any{
				"protocol":  "openai-responses",
				"baseURL":   "https://example.test/v1",
				"model":     "upstream-model",
				"apiKeyEnv": "TEST_API_KEY",
				"capabilities": map[string]any{
					"tools":     true,
					"reasoning": true,
				},
				"limits": map[string]any{
					"contextWindow":   100000,
					"maxOutputTokens": 4096,
				},
			},
		},
	})

	registry, resolved, err := LoadRegistry(path)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if resolved != path {
		t.Fatalf("resolved path = %q", resolved)
	}
	target, err := registry.Resolve("reasoning-large")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if target.Protocol != ProtocolOpenAIResponses || target.Model != "upstream-model" {
		t.Fatalf("target = %#v", target)
	}
	metadata := target.Metadata("reasoning-large")
	if metadata.ContextWindow != 100000 || !metadata.SupportsTools || !metadata.SupportsReasoning {
		t.Fatalf("metadata = %#v", metadata)
	}
}

func TestLoadRegistryRejectsRouteLikeMissingTarget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.json")
	writeRegistry(t, path, map[string]any{
		"models": map[string]any{
			"reasoning-large": map[string]any{
				"routes": []any{map[string]any{"endpoint": "x"}},
			},
		},
	})

	_, _, err := LoadRegistry(path)
	if err == nil {
		t.Fatalf("LoadRegistry error = nil")
	}
}

func TestClientGenerateOpenAIResponsesOverHTTP(t *testing.T) {
	var sawModel string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		sawModel, _ = payload["model"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		events := []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": "resp_test", "model": "upstream-model"}},
			{"type": "response.output_text.delta", "delta": "hello"},
			{"type": "response.completed", "response": map[string]any{"id": "resp_test", "model": "upstream-model", "status": "completed", "usage": map[string]any{"input_tokens": 2, "output_tokens": 3}}},
		}
		for _, event := range events {
			data, _ := json.Marshal(event)
			w.Write([]byte("data: "))
			w.Write(data)
			w.Write([]byte("\n\n"))
		}
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	dir := t.TempDir()
	modelFile := filepath.Join(dir, "model.json")
	registryFile := filepath.Join(dir, "registry.json")
	streamFile := filepath.Join(dir, "model-stream.jsonl")
	if err := os.WriteFile(modelFile, []byte(`{"model":"reasoning-large","options":{"maxTokens":128}}`), 0644); err != nil {
		t.Fatal(err)
	}
	writeRegistry(t, registryFile, map[string]any{
		"models": map[string]any{
			"reasoning-large": map[string]any{
				"protocol":  "openai-responses",
				"baseURL":   server.URL + "/v1",
				"model":     "upstream-model",
				"apiKeyEnv": "TEST_OPENAI_RESPONSES_KEY",
				"capabilities": map[string]any{
					"tools": true,
				},
				"limits": map[string]any{
					"contextWindow":   100000,
					"maxOutputTokens": 4096,
				},
			},
		},
	})
	t.Setenv("RELAY_MODEL_REGISTRY", registryFile)
	t.Setenv("TEST_OPENAI_RESPONSES_KEY", "test-key")
	streamStore, err := storage.NewAppendOnlyRecordStore(streamFile)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(modelFile, streamStore)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	var streamed int
	client.SetStreamEventCallback(func(map[string]any) { streamed++ })

	resp, err := client.Generate(nil, &contracts.ModelRequest{
		Model:    "reasoning-large",
		System:   "You are helpful.",
		Messages: []contracts.ContextMessage{{Role: "user", Content: json.RawMessage("\"hello\"")}},
		Tools: []contracts.ToolDefinition{{
			Name:       "read",
			Parameters: map[string]any{"type": "object"},
		}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if sawModel != "upstream-model" {
		t.Fatalf("payload model = %q", sawModel)
	}
	if len(resp.Content) != 1 || resp.Content[0].Text != "hello" {
		t.Fatalf("response content = %#v", resp.Content)
	}
	if resp.Usage == nil || resp.Usage.Input != 2 || resp.Usage.Output != 3 {
		t.Fatalf("usage = %#v", resp.Usage)
	}
	if streamed == 0 {
		t.Fatalf("stream callback was not invoked")
	}
}

func writeRegistry(t *testing.T, path string, payload map[string]any) {
	t.Helper()
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestClassifyHTTPErrorRateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
	}))
	defer server.Close()

	req, _ := http.NewRequest("GET", server.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	err = classifyHTTPError("test", resp)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var rateLimitErr *contracts.LLMRateLimitError
	if !errors.As(err, &rateLimitErr) {
		t.Fatalf("expected LLMRateLimitError, got %T: %v", err, err)
	}
	if !contracts.IsRetryableLLMError(err) {
		t.Fatal("expected retryable error")
	}
}

func TestClassifyHTTPErrorServerError(t *testing.T) {
	for _, status := range []int{500, 502, 503, 504} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			w.Write([]byte(`server error`))
		}))
		req, _ := http.NewRequest("GET", server.URL, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		err = classifyHTTPError("test", resp)
		resp.Body.Close()
		server.Close()

		var serverErr *contracts.LLMServerError
		if !errors.As(err, &serverErr) {
			t.Fatalf("status %d: expected LLMServerError, got %T: %v", status, err, err)
		}
		if !contracts.IsRetryableLLMError(err) {
			t.Fatalf("status %d: expected retryable error", status)
		}
	}
}

func TestClassifyHTTPErrorContextOverflow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"message":"context_length_exceeded: reduce the length of the messages"}}`))
	}))
	defer server.Close()

	req, _ := http.NewRequest("GET", server.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	err = classifyHTTPError("test", resp)
	var overflowErr *contracts.LLMContextOverflowError
	if !errors.As(err, &overflowErr) {
		t.Fatalf("expected LLMContextOverflowError, got %T: %v", err, err)
	}
	if contracts.IsRetryableLLMError(err) {
		t.Fatal("context overflow should NOT be retryable")
	}
}

func TestGenerateWithRetryStopsOnNonRetryable(t *testing.T) {
	callCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"message":"context_length_exceeded: reduce the length"}}`))
	}))
	defer server.Close()

	dir := t.TempDir()
	modelFile := filepath.Join(dir, "model.json")
	registryFile := filepath.Join(dir, "registry.json")
	streamFile := filepath.Join(dir, "model-stream.jsonl")

	if err := os.WriteFile(modelFile, []byte(`{"model":"test","options":{"maxRetries":3}}`), 0644); err != nil {
		t.Fatal(err)
	}
	writeRegistry(t, registryFile, map[string]any{
		"models": map[string]any{
			"test": map[string]any{
				"protocol":   "openai-responses",
				"baseURL":    server.URL + "/v1",
				"model":      "test-model",
				"apiKeyEnv":  "TEST_KEY",
				"maxRetries": 3,
				"capabilities": map[string]any{
					"tools": true,
				},
				"limits": map[string]any{
					"contextWindow":   100000,
					"maxOutputTokens": 4096,
				},
			},
		},
	})
	t.Setenv("RELAY_MODEL_REGISTRY", registryFile)
	t.Setenv("TEST_KEY", "test-key")

	streamStore, err := storage.NewAppendOnlyRecordStore(streamFile)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(modelFile, streamStore)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.Generate(nil, &contracts.ModelRequest{
		Model:    "test",
		Messages: []contracts.ContextMessage{{Role: "user", Content: json.RawMessage("\"hello\"")}},
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if callCount != 1 {
		t.Fatalf("expected 1 call for non-retryable error, got %d", callCount)
	}
}

func TestGenerateWithRetryRetriesOnServerError(t *testing.T) {
	callCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if callCount < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`server error`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		events := []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": "resp_test", "model": "test-model"}},
			{"type": "response.output_text.delta", "delta": "ok"},
			{"type": "response.completed", "response": map[string]any{"id": "resp_test", "model": "test-model", "status": "completed", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}},
		}
		for _, event := range events {
			data, _ := json.Marshal(event)
			w.Write([]byte("data: "))
			w.Write(data)
			w.Write([]byte("\n\n"))
		}
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	dir := t.TempDir()
	modelFile := filepath.Join(dir, "model.json")
	registryFile := filepath.Join(dir, "registry.json")
	streamFile := filepath.Join(dir, "model-stream.jsonl")

	if err := os.WriteFile(modelFile, []byte(`{"model":"test","options":{"maxRetries":3}}`), 0644); err != nil {
		t.Fatal(err)
	}
	writeRegistry(t, registryFile, map[string]any{
		"models": map[string]any{
			"test": map[string]any{
				"protocol":   "openai-responses",
				"baseURL":    server.URL + "/v1",
				"model":      "test-model",
				"apiKeyEnv":  "TEST_KEY",
				"maxRetries": 3,
				"capabilities": map[string]any{
					"tools": true,
				},
				"limits": map[string]any{
					"contextWindow":   100000,
					"maxOutputTokens": 4096,
				},
			},
		},
	})
	t.Setenv("RELAY_MODEL_REGISTRY", registryFile)
	t.Setenv("TEST_KEY", "test-key")

	streamStore, err := storage.NewAppendOnlyRecordStore(streamFile)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(modelFile, streamStore)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	resp, err := client.Generate(nil, &contracts.ModelRequest{
		Model:    "test",
		Messages: []contracts.ContextMessage{{Role: "user", Content: json.RawMessage("\"hello\"")}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if callCount != 3 {
		t.Fatalf("expected 3 calls (2 retries + success), got %d", callCount)
	}
	if len(resp.Content) != 1 || resp.Content[0].Text != "ok" {
		t.Fatalf("response = %#v", resp.Content)
	}
}
