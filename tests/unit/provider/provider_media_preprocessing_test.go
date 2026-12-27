package provider_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"relay/ext/provider"
	"relay/internal/trace"
)

func makeTestPNG(t *testing.T, w, h int) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*7 + y*3) & 0xff),
				G: uint8((x*11 + y*5) & 0xff),
				B: uint8((x*13 + y*17) & 0xff),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestProviderMediaResizePassthroughAndDegradation(t *testing.T) {
	// 1. Small image within limits -> untouched byte-for-byte.
	smallB64 := makeTestPNG(t, 120, 80)
	reqSmall := trace.ModelRequest{
		Model: "claude-sonnet-4-5",
		Messages: []trace.ModelMessage{{
			Role: "user",
			Content: []trace.Block{{
				Type:      trace.BlockMedia,
				MediaType: "image/png",
				Data:      smallB64,
				Label:     "small.png",
			}},
		}},
	}
	compatAnth := provider.ResolveCompat(provider.ProtocolAnthropic, "https://api.anthropic.com", "claude-sonnet-4-5", nil)
	outSmall := provider.PrepareRequestMedia(reqSmall, provider.ProtocolAnthropic, compatAnth)
	if outSmall.Messages[0].Content[0].Data != smallB64 {
		t.Fatalf("small image within limits must pass through verbatim")
	}

	// 2. Oversized 1600x800 image for Anthropic (default max edge 1568) -> resized to 1568x784, original untouched.
	bigB64 := makeTestPNG(t, 1600, 800)
	reqBig := trace.ModelRequest{
		Model: "claude-sonnet-4-5",
		Messages: []trace.ModelMessage{{
			Role: "user",
			Content: []trace.Block{{
				Type:      trace.BlockMedia,
				MediaType: "image/png",
				Data:      bigB64,
				Label:     "big.png",
			}},
		}},
	}
	outBig := provider.PrepareRequestMedia(reqBig, provider.ProtocolAnthropic, compatAnth)
	if reqBig.Messages[0].Content[0].Data != bigB64 {
		t.Fatalf("PrepareRequestMedia must NOT mutate caller request in place")
	}
	gotBlk := outBig.Messages[0].Content[0]
	if gotBlk.Type != trace.BlockMedia {
		t.Fatalf("expected BlockMedia after resize, got %+v", gotBlk)
	}
	raw, err := base64.StdEncoding.DecodeString(gotBlk.Data)
	if err != nil {
		t.Fatalf("decode resized base64: %v", err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode resized image config: %v", err)
	}
	if cfg.Width != 1568 || cfg.Height != 784 {
		t.Fatalf("expected resized 1568x784, got %dx%d", cfg.Width, cfg.Height)
	}

	// 3. Explicit MaxImageEdge: -1 disables resizing.
	noResize := provider.ResolveCompat(provider.ProtocolAnthropic, "https://api.anthropic.com", "claude-sonnet-4-5", &provider.CompatConfig{MaxImageEdge: -1})
	outRaw := provider.PrepareRequestMedia(reqBig, provider.ProtocolAnthropic, noResize)
	if outRaw.Messages[0].Content[0].Data != bigB64 {
		t.Fatalf("MaxImageEdge=-1 should bypass image resizing")
	}

	// 4. Tight byte budget triggers JPEG transcoding; impossibly tiny budget degrades explicitly.
	medB64 := makeTestPNG(t, 400, 200)
	reqMed := trace.ModelRequest{
		Model: "gpt-4o",
		Messages: []trace.ModelMessage{{
			Role: "user",
			Content: []trace.Block{{
				Type:      trace.BlockMedia,
				MediaType: "image/png",
				Data:      medB64,
				Label:     "med.png",
			}},
		}},
	}
	// 5KiB is below the PNG re-encode size (7081 bytes) but above the JPEG
	// transcode size, so this deterministically exercises the JPEG path.
	tightBudget := provider.ResolveCompat(provider.ProtocolOpenAIChat, "https://api.openai.com", "gpt-4o", &provider.CompatConfig{MaxImageBytes: 5 * 1024})
	outTight := provider.PrepareRequestMedia(reqMed, provider.ProtocolOpenAIChat, tightBudget)
	tightBlk := outTight.Messages[0].Content[0]
	tightRaw, _ := base64.StdEncoding.DecodeString(tightBlk.Data)
	if tightBlk.Type != trace.BlockMedia || tightBlk.MediaType != "image/jpeg" || len(tightRaw) > 5*1024 {
		t.Fatalf("expected JPEG compressed <=5KiB, got type=%s mime=%s bytes=%d", tightBlk.Type, tightBlk.MediaType, len(tightRaw))
	}

	impossibleBudget := provider.ResolveCompat(provider.ProtocolOpenAIChat, "https://api.openai.com", "gpt-4o", &provider.CompatConfig{MaxImageBytes: 64})
	outOmit := provider.PrepareRequestMedia(reqMed, provider.ProtocolOpenAIChat, impossibleBudget)
	omitBlk := outOmit.Messages[0].Content[0]
	if omitBlk.Type != trace.BlockText || !strings.Contains(omitBlk.Text, `omitted="exceeds_max_bytes"`) {
		t.Fatalf("expected explicit exceeds_max_bytes degradation, got %+v", omitBlk)
	}

	// 5. Unsupported MIME (PDF on openai_chat) degrades explicitly; Anthropic & Gemini preserve it.
	pdfB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 sample"))
	reqPDF := trace.ModelRequest{
		Model: "gpt-4o",
		Messages: []trace.ModelMessage{{
			Role: "user",
			Content: []trace.Block{{
				Type:      trace.BlockMedia,
				MediaType: "application/pdf",
				Data:      pdfB64,
				Label:     "spec.pdf",
			}},
		}},
	}
	compatOAI := provider.ResolveCompat(provider.ProtocolOpenAIChat, "https://api.openai.com", "gpt-4o", nil)
	outOAIPDF := provider.PrepareRequestMedia(reqPDF, provider.ProtocolOpenAIChat, compatOAI)
	if blk := outOAIPDF.Messages[0].Content[0]; blk.Type != trace.BlockText || !strings.Contains(blk.Text, `omitted="unsupported_mime"`) || !strings.Contains(blk.Text, "application/pdf") {
		t.Fatalf("expected explicit unsupported_mime degradation for PDF on openai_chat, got %+v", blk)
	}
	outAnthPDF := provider.PrepareRequestMedia(reqPDF, provider.ProtocolAnthropic, compatAnth)
	if blk := outAnthPDF.Messages[0].Content[0]; blk.Type != trace.BlockMedia || blk.MediaType != "application/pdf" {
		t.Fatalf("expected Anthropic to keep application/pdf natively, got %+v", blk)
	}
}

func TestProviderStreamAppliesMediaPreprocessingOnWire(t *testing.T) {
	var seenBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seenBody = string(b)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		c1, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-media", "object": "chat.completion.chunk", "model": "gpt-4o",
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": "ok"}}},
		})
		c2, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-media", "object": "chat.completion.chunk", "model": "gpt-4o",
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", c1, c2)
		fl.Flush()
	}))
	defer srv.Close()

	t.Setenv("TEST_MEDIA_KEY", "k")
	client := provider.NewClientWithTransport(provider.TransportConfig{
		Protocol:  provider.ProtocolOpenAIChat,
		BaseURL:   srv.URL + "/v1",
		APIKeyEnv: "TEST_MEDIA_KEY",
		Compat:    &provider.CompatConfig{MaxImageEdge: 256},
	})

	req := trace.ModelRequest{
		Model: "gpt-4o",
		Messages: []trace.ModelMessage{{
			Role: "user",
			Content: []trace.Block{
				{Type: trace.BlockText, Text: "inspect"},
				{Type: trace.BlockMedia, MediaType: "image/png", Data: makeTestPNG(t, 600, 300), Label: "wide.png"},
				{Type: trace.BlockMedia, MediaType: "audio/mpeg", Data: base64.StdEncoding.EncodeToString([]byte("fake-mp3")), Label: "clip.mp3"},
			},
		}},
	}
	if _, err := client.Stream(context.Background(), req, nil); err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if !strings.Contains(seenBody, `omitted=\"unsupported_mime\"`) || !strings.Contains(seenBody, "audio/mpeg") {
		t.Fatalf("expected wire payload to include explicit audio/mpeg degradation notice, got:\n%s", seenBody)
	}
	// Extract image_url data URI from wire payload and verify it was resized to 256x128.
	var payload struct {
		Messages []struct {
			Content []struct {
				Type     string `json:"type"`
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(seenBody), &payload); err != nil {
		t.Fatalf("unmarshal wire payload: %v", err)
	}
	foundImg := false
	for _, c := range payload.Messages[0].Content {
		if c.Type == "image_url" {
			foundImg = true
			_, b64, ok := strings.Cut(c.ImageURL.URL, ",")
			if !ok {
				t.Fatalf("bad data uri: %s", c.ImageURL.URL)
			}
			raw, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				t.Fatalf("decode wire image: %v", err)
			}
			cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("decode wire image config: %v", err)
			}
			if cfg.Width != 256 || cfg.Height != 128 {
				t.Fatalf("expected wire image resized to 256x128, got %dx%d", cfg.Width, cfg.Height)
			}
		}
	}
	if !foundImg {
		t.Fatalf("expected image_url block in wire payload")
	}
}
