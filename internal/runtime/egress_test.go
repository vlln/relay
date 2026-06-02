package runtime

import (
	"io"
	"os"
	"strings"
	"testing"
)

func TestTextEgressSinkDoesNotDuplicateResult(t *testing.T) {
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = oldStdout
	}()

	sink := &TextEgressSink{}
	sink.OnEvent(map[string]any{
		"type": "message",
		"message": map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "text", "text": "hello"},
			},
		},
	})
	sink.OnEvent(map[string]any{
		"type":   "result",
		"result": "hello",
	})

	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "hello" {
		t.Fatalf("stdout = %q, want hello", got)
	}
}
