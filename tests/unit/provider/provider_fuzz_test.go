package provider_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"relay/internal/provider"
	"relay/internal/trace"
	"relay/tests/testutil"
	"sync/atomic"
	"testing"
	"time"
)

func FuzzProviderAllProtocolsSSE(f *testing.F) {
	f.Add([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\"}}\n\n"))
	f.Add([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"arguments\":\"{\\\"x\\\":\"}}]}}]}\n\ndata: [DONE]\n\n"))
	f.Add([]byte("data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"bash\"}}\n\n"))
	f.Add([]byte("\xff\xfe\x00{\"broken\":"))

	var body atomic.Value
	body.Store([]byte("data: [DONE]\n\n"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(body.Load().([]byte))
	}))
	f.Cleanup(srv.Close)

	protocols := []string{"anthropic", "openai_chat", "openai_responses"}
	clients := make([]*provider.Client, len(protocols))
	for i, proto := range protocols {
		clients[i] = provider.NewClient(testutil.MakeProfileForProtocol(f, proto, srv.URL, nil))
	}
	req := trace.ModelRequest{Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "fuzz"}}}}}

	f.Fuzz(func(t *testing.T, payload []byte) {
		if len(payload) > 64*1024 {
			return
		}
		body.Store(payload)
		for _, client := range clients {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = client.Stream(ctx, req, func(provider.Delta) {})
			cancel()
		}
	})
}
