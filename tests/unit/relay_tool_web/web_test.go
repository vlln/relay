package relay_tool_web_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
	"strings"
	"testing"
	"time"
)

func TestRelayToolWeb(t *testing.T) {
	webBin := testutil.BuildBinary(t, "ext/relay-tool-web")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><head><title>Doc</title><script>evil()</script><style>body{}</style></head><body><h1>Hello Relay</h1><p>World &amp; Agents</p></body></html>`)
	}))
	defer srv.Close()

	t.Setenv("RELAY_TOOL_WEB", webBin)
	t.Setenv("RELAY_WEB_ALLOW_PRIVATE", "1")
	reg := runtime.NewRegistry()
	reg.RegisterDefaultWeb(5 * time.Second)
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{
		{Type: trace.BlockToolUse, ID: "w1", Name: "web_fetch", Input: map[string]any{"url": srv.URL + "/doc"}},
		{Type: trace.BlockToolUse, ID: "w2", Name: "web_fetch", Input: map[string]any{"url": srv.URL + "/missing"}},
	}, nil, nil)
	if aborted || len(res) != 2 {
		t.Fatalf("unexpected web_fetch result: aborted=%v res=%#v", aborted, res)
	}
	if res[0].IsError || !strings.Contains(res[0].Content, "Hello Relay") || !strings.Contains(res[0].Content, "World & Agents") || strings.Contains(res[0].Content, "evil()") {
		t.Fatalf("unexpected HTML extraction: %#v", res[0])
	}
	if !res[1].IsError || !strings.Contains(res[1].Content, "HTTP 404") {
		t.Fatalf("expected HTTP 404 error, got %#v", res[1])
	}
}

func TestWebFetch_MultibyteUTF8Truncation(t *testing.T) {
	webBin := testutil.BuildBinary(t, "ext/relay-tool-web")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, strings.Repeat("中", 100))
	}))
	defer srv.Close()

	t.Setenv("RELAY_TOOL_WEB", webBin)
	t.Setenv("RELAY_WEB_ALLOW_PRIVATE", "1")
	reg := runtime.NewRegistry()
	reg.RegisterDefaultWeb(5 * time.Second)
	defer reg.Close()

	// max_chars=10 splits inside a 3-byte UTF-8 rune if sliced naively by bytes.
	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "w_utf8", Name: "web_fetch",
		Input: map[string]any{"url": srv.URL, "max_chars": 10},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("unexpected web_fetch result: aborted=%v res=%#v", aborted, res)
	}
	if strings.ContainsRune(res[0].Content, '\ufffd') {
		t.Fatalf("web_fetch split multi-byte UTF-8 rune, producing U+FFFD: %q", res[0].Content)
	}
}

func TestWebFetch_BlocksPrivateAndLoopbackByDefault(t *testing.T) {
	webBin := testutil.BuildBinary(t, "ext/relay-tool-web")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "SECRET_INTERNAL_SERVICE")
	}))
	defer srv.Close()

	t.Setenv("RELAY_TOOL_WEB", webBin)
	t.Setenv("RELAY_WEB_ALLOW_PRIVATE", "")
	reg := runtime.NewRegistry()
	reg.RegisterDefaultWeb(5 * time.Second)
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{
		{Type: trace.BlockToolUse, ID: "s1", Name: "web_fetch", Input: map[string]any{"url": srv.URL}},
		{Type: trace.BlockToolUse, ID: "s2", Name: "web_fetch", Input: map[string]any{"url": "http://169.254.169.254/latest/meta-data/"}},
	}, nil, nil)
	if aborted || len(res) != 2 {
		t.Fatalf("unexpected result: aborted=%v res=%#v", aborted, res)
	}
	for i, r := range res {
		if !r.IsError || !strings.Contains(r.Content, "blocked private/loopback/link-local") {
			t.Fatalf("case %d: expected SSRF block error, got %#v", i, r)
		}
		if strings.Contains(r.Content, "SECRET_INTERNAL_SERVICE") {
			t.Fatalf("case %d: leaked internal service body", i)
		}
	}
}
