package ipc

import (
	"bytes"
	"strings"
	"testing"
)

func TestJsonlChannelReceivesLargeFrame(t *testing.T) {
	payload := strings.Repeat("x", 128*1024)
	var buf bytes.Buffer
	buf.WriteString(`{"type":"large","content":"`)
	buf.WriteString(payload)
	buf.WriteString("\"}\n")

	frame, err := NewJsonlChannel(&buf).Receive()
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if frame["type"] != "large" || frame["content"] != payload {
		t.Fatalf("frame = %#v", frame)
	}
}

func TestJsonlChannelRejectsMalformedFrame(t *testing.T) {
	buf := bytes.NewBufferString("{bad json}\n")

	_, err := NewJsonlChannel(buf).Receive()
	if err == nil || !strings.Contains(err.Error(), "malformed JSON frame") {
		t.Fatalf("err = %v, want malformed JSON frame", err)
	}
}
