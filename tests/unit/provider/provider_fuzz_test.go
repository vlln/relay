package provider_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"relay/internal/provider"
	"relay/internal/trace"
	"relay/tests/testutil"
	"strings"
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

func FuzzProviderRetryAfterHeader(f *testing.F) {
	f.Add("0")
	f.Add("5")
	f.Add("-10")
	f.Add("86400")
	f.Add("999999999999999999999999999999")
	f.Add("Wed, 21 Oct 2099 07:28:00 GMT")
	f.Add("Wed, 21 Oct 2015 07:28:00 GMT")
	f.Add("not-a-date")
	f.Add("   42   ")

	var headerVal atomic.Value
	headerVal.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := headerVal.Load().(string); v != "" {
			w.Header().Set("Retry-After", v)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate_limit"}`))
	}))
	f.Cleanup(srv.Close)

	client := provider.NewClient(testutil.MakeProfileForProtocol(f, "openai_chat", srv.URL, nil))
	req := trace.ModelRequest{Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}}}}

	f.Fuzz(func(t *testing.T, raw string) {
		// Strip CR/LF so net/http can legally emit the header line.
		clean := strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == 0 {
				return -1
			}
			return r
		}, raw)
		if len(clean) > 256 {
			clean = clean[:256]
		}
		headerVal.Store(clean)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := client.Stream(ctx, req, func(provider.Delta) {})
		cancel()
		if err == nil {
			t.Fatalf("expected HTTP 429 error")
		}
		var he *provider.HTTPError
		if !errors.As(err, &he) {
			return
		}
		if he.RetryAfter < 0 || he.RetryAfter > 24*time.Hour {
			t.Fatalf("RetryAfter out of bounds [0, 24h] for header %q: %v", clean, he.RetryAfter)
		}
	})
}
