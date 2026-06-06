package session

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"relay-go/internal/ipc"
)

type blockingReadWriter struct{}

func (blockingReadWriter) Read(_ []byte) (int, error) {
	select {}
}

func (blockingReadWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestReceiveWithContextCancelsBeforeTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()

	_, err := receiveWithContext(ctx, ipc.NewJsonlChannel(blockingReadWriter{}), time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context canceled", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("cancel took %v", elapsed)
	}
}

type immediateEOFReadWriter struct{}

func (immediateEOFReadWriter) Read(_ []byte) (int, error) {
	return 0, io.EOF
}

func (immediateEOFReadWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestReceiveWithContextReturnsChannelErrors(t *testing.T) {
	_, err := receiveWithContext(context.Background(), ipc.NewJsonlChannel(immediateEOFReadWriter{}), time.Hour)
	if err == nil || !strings.Contains(err.Error(), "disconnected") {
		t.Fatalf("err = %v, want disconnected error", err)
	}
}
