// Smoke self-verification of the ACP client harness against the in-process
// stub server (container 0006 gate: 系统测试框架可跑冒烟).
package e2e

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSmokeACPInitializeAndSessionNew(t *testing.T) {
	client, _ := stubPair(t)

	result, rpcErr := client.call("initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	})
	if rpcErr != nil {
		t.Fatalf("initialize: %v", rpcErr)
	}
	var init struct {
		ProtocolVersion   int            `json:"protocolVersion"`
		AgentCapabilities map[string]any `json:"agentCapabilities"`
		AuthMethods       []any          `json:"authMethods"`
	}
	if err := json.Unmarshal(result, &init); err != nil {
		t.Fatalf("decode initialize result: %v", err)
	}
	if init.ProtocolVersion != 1 {
		t.Fatalf("protocolVersion = %d, want 1", init.ProtocolVersion)
	}
	if init.AgentCapabilities["loadSession"] != true {
		t.Fatalf("loadSession capability missing: %v", init.AgentCapabilities)
	}

	result, rpcErr = client.call("session/new", map[string]any{"cwd": "/tmp", "mcpServers": []any{}})
	if rpcErr != nil {
		t.Fatalf("session/new: %v", rpcErr)
	}
	var sess struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(result, &sess); err != nil || sess.SessionID == "" {
		t.Fatalf("session/new result = %q, err = %v", result, err)
	}
}

func TestSmokeACPPromptChunksAndStopReason(t *testing.T) {
	client, _ := stubPair(t)

	result, rpcErr := client.call("session/prompt", map[string]any{
		"sessionId": "stub-session-1",
		"prompt":    []map[string]any{{"type": "text", "text": "hi"}},
	})
	if rpcErr != nil {
		t.Fatalf("prompt: %v", rpcErr)
	}
	var resp struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(result, &resp); err != nil || resp.StopReason != "end_turn" {
		t.Fatalf("stopReason = %q, err = %v", result, err)
	}
	if got := client.Chunks("m-1"); got != "hello stub world" {
		t.Fatalf("chunks = %q", got)
	}
	kinds := strings.Join(client.UpdateKinds(), ",")
	if strings.Count(kinds, "agent_message_chunk") != 3 {
		t.Fatalf("update kinds = %v", kinds)
	}
}

func TestSmokeACPCancelInterruptsSlowPrompt(t *testing.T) {
	client, _ := stubPair(t)

	type outcome struct {
		result json.RawMessage
		err    *acpError
	}
	done := make(chan outcome, 1)
	go func() {
		r, e := client.call("session/prompt", map[string]any{
			"sessionId": "stub-session-1", "_slow": true,
			"prompt": []map[string]any{{"type": "text", "text": "slow"}},
		})
		done <- outcome{r, e}
	}()

	// Deterministic sync: wait for the stub's "started" handshake chunk,
	// then cancel (never a fixed sleep).
	client.WaitUpdate(func(u map[string]any) bool {
		inner, ok := u["update"].(map[string]any)
		return ok && inner["messageId"] == "m-slow"
	})
	client.notify("session/cancel", map[string]any{"sessionId": "stub-session-1"})

	o := <-done
	if o.err != nil {
		t.Fatalf("slow prompt: %v", o.err)
	}
	var resp struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(o.result, &resp); err != nil || resp.StopReason != "cancelled" {
		t.Fatalf("stopReason = %q, want cancelled", o.result)
	}
}

func TestSmokeACPPermissionRoundTrip(t *testing.T) {
	client, _ := stubPair(t)

	seen := make(chan map[string]any, 1)
	client.permHandler = func(params map[string]any) (any, *acpError) {
		seen <- params
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow"}}, nil
	}

	result, rpcErr := client.call("session/prompt", map[string]any{
		"sessionId": "stub-session-1", "_askPermission": true,
		"prompt": []map[string]any{{"type": "text", "text": "ask"}},
	})
	if rpcErr != nil {
		t.Fatalf("prompt: %v", rpcErr)
	}
	params := <-seen
	tc, ok := params["toolCall"].(map[string]any)
	if !ok || tc["toolCallId"] != "tc-stub" {
		t.Fatalf("permission params = %v", params)
	}
	if got := client.Chunks("m-perm"); !strings.Contains(got, "outcome=selected") {
		t.Fatalf("outcome chunk = %q", got)
	}
	var resp struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(result, &resp); err != nil || resp.StopReason != "end_turn" {
		t.Fatalf("stopReason = %q", result)
	}
}

func TestSmokeACPUnknownMethodAndUnknownNotification(t *testing.T) {
	client, _ := stubPair(t)

	if _, rpcErr := client.call("nonexistent/method", nil); rpcErr == nil || rpcErr.Code != -32601 {
		t.Fatalf("unknown method err = %v, want -32601", rpcErr)
	}

	// Unknown notification: ignored per ACP extensibility rules; the
	// connection must stay usable afterwards.
	client.notify("vendor/unknown", map[string]any{"x": 1})
	if _, rpcErr := client.call("session/new", map[string]any{"cwd": "/tmp"}); rpcErr != nil {
		t.Fatalf("session/new after unknown notification: %v", rpcErr)
	}
}
