package relay_tool_web_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
)

func TestRelayToolWebSanitizesAndCapsLargeHTMLErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, "<html><head><script>secret_js_noise();</script></head><body><h1>Not Found</h1><p>%s</p></body></html>",
			strings.Repeat("error-padding-chunk ", 5000))
	}))
	defer srv.Close()

	webBin := testutil.BuildBinary(t, "ext/relay-tool-web")
	reg := runtime.NewRegistry()
	reg.RegisterExternal("web", runtime.ExternalToolConfig{
		Name:      "web",
		Command:   webBin,
		Args:      []string{"--allow-private", "--timeout-ms", "5000"},
		TimeoutMs: 10000,
		Tools:     []string{"web_fetch"},
	})
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "web-404-cap",
		Name:  "web_fetch",
		Input: map[string]any{"url": srv.URL + "/missing"},
	}}, nil, nil)
	if aborted || len(res) != 1 {
		t.Fatalf("unexpected execute result: aborted=%v res=%#v", aborted, res)
	}
	if !res[0].IsError {
		t.Fatalf("expected 404 to return IsError=true")
	}
	out := res[0].Content
	if strings.Contains(out, "secret_js_noise") || strings.Contains(out, "<html>") {
		t.Fatalf("expected HTML/script tags stripped from 404 body, got prefix: %q", out[:min(len(out), 200)])
	}
	if !strings.Contains(out, "[truncated]") {
		t.Fatalf("expected large 404 body to be truncated, len=%d", len(out))
	}
	if len(out) > 2500 {
		t.Fatalf("expected 404 error body capped <= 2500 bytes, got %d bytes", len(out))
	}
}
