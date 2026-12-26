package relay_tool_pi_test

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"relay/ext/relay-tool-pi/app"
)

// TestPhiR3PiLargeOutputTruncationAndReadPaginationRoundTrip verifies:
//  1. `bash` output exceeding 2000 lines / 50KB is tail-truncated within budget, preserves the
//     final line, and writes the complete untruncated output to a readable temp file.
//  2. Paginating that temp file via `read` following its own `Use offset=N to continue.` hints
//     reconstructs all 2500 lines with zero gaps or duplicates (metamorphic round-trip).
//  3. A single line exceeding 50KB (no newlines) does NOT produce empty/corrupted bash output.
func TestPhiR3PiLargeOutputTruncationAndReadPaginationRoundTrip(t *testing.T) {
	dir := t.TempDir()
	h := app.NewHandler(dir)
	ctx := context.Background()

	// 1. Multi-line >2000 lines / >50KB bash output
	out, isErr := h(ctx, "bash", map[string]any{
		"command": "for ((i=1; i<=2500; i++)); do printf 'LINE-%04d-payload-abcdefghijklmnopqrstuvwxyz\\n' \"$i\"; done",
	}, nil)
	if isErr {
		t.Fatalf("large bash output unexpectedly errored: %s", out)
	}
	if !strings.Contains(out, "LINE-2500-payload") {
		t.Fatalf("tail truncation lost final line LINE-2500")
	}
	reTmp := regexp.MustCompile(`Full output: ([^\]]+)\]`)
	m := reTmp.FindStringSubmatch(out)
	if len(m) < 2 {
		t.Fatalf("expected Full output temp file notice in truncated bash output, got tail=%q", out[max(0, len(out)-300):])
	}
	tmpPath := strings.TrimSpace(m[1])
	defer os.Remove(tmpPath)

	fullBytes, err := os.ReadFile(tmpPath)
	if err != nil {
		t.Fatalf("could not read full output temp file %s: %v", tmpPath, err)
	}
	if !strings.Contains(string(fullBytes), "LINE-0001-payload") || !strings.Contains(string(fullBytes), "LINE-2500-payload") {
		t.Fatalf("temp file %s missing start/end lines", tmpPath)
	}

	// 2. Metamorphic pagination round-trip with `read` following offset hints
	reNext := regexp.MustCompile(`Use offset=(\d+) to continue\.`)
	offset := 1
	var reconstructed []string
	for pages := 0; pages < 20; pages++ {
		page, rErr := h(ctx, "read", map[string]any{
			"path":   tmpPath,
			"offset": float64(offset),
		}, nil)
		if rErr {
			t.Fatalf("read page offset=%d failed: %s", offset, page)
		}
		body := page
		nextOffset := 0
		if idx := strings.LastIndex(page, "\n\n[Showing lines "); idx != -1 {
			notice := page[idx:]
			body = page[:idx]
			if nm := reNext.FindStringSubmatch(notice); len(nm) == 2 {
				nextOffset, _ = strconv.Atoi(nm[1])
			}
		}
		for _, ln := range strings.Split(body, "\n") {
			if strings.HasPrefix(ln, "LINE-") {
				reconstructed = append(reconstructed, ln)
			}
		}
		if nextOffset == 0 {
			break
		}
		if nextOffset <= offset {
			t.Fatalf("pagination did not advance: offset=%d nextOffset=%d", offset, nextOffset)
		}
		offset = nextOffset
	}
	if len(reconstructed) != 2500 {
		t.Fatalf("metamorphic read pagination reconstructed %d lines, want 2500", len(reconstructed))
	}
	for i := 1; i <= 2500; i++ {
		wantPrefix := fmt.Sprintf("LINE-%04d-payload", i)
		if !strings.HasPrefix(reconstructed[i-1], wantPrefix) {
			t.Fatalf("line %d mismatch: got %q want prefix %q", i, reconstructed[i-1], wantPrefix)
		}
	}

	// 3. Single >50KB line (no newlines) boundary in bash truncateTail
	singleOut, sErr := h(ctx, "bash", map[string]any{
		"command": "printf '%060000dEND_MARKER' 0",
	}, nil)
	if sErr {
		t.Fatalf("single-line 60KB bash output errored: %s", singleOut)
	}
	if sm := reTmp.FindStringSubmatch(singleOut); len(sm) == 2 {
		defer os.Remove(strings.TrimSpace(sm[1]))
	}
	if !strings.Contains(singleOut, "END_MARKER") {
		t.Fatalf("single-line >50KB bash output dropped entire line including END_MARKER: %q", singleOut)
	}
}
