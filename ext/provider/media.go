package provider

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"strings"

	"relay/internal/trace"
)

const (
	defaultAnthropicMaxImageEdge  = 1568
	defaultOpenAIMaxImageEdge     = 2048
	defaultGeminiMaxImageEdge     = 3072
	defaultAnthropicMaxImageBytes = 5 * 1024 * 1024
	defaultOpenAIMaxImageBytes    = 20 * 1024 * 1024
	defaultGeminiMaxImageBytes    = 20 * 1024 * 1024
)

// PrepareRequestMedia adapts trace.BlockMedia blocks to the target provider's
// MIME, resolution, and byte-size constraints in memory right before wire
// serialization. Stored CAS blobs and the caller's slices are never mutated.
func PrepareRequestMedia(req trace.ModelRequest, protocol string, compat ResolvedCompat) trace.ModelRequest {
	hasMedia := false
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == trace.BlockMedia {
				hasMedia = true
				break
			}
		}
		if hasMedia {
			break
		}
	}
	if !hasMedia {
		return req
	}

	msgs := make([]trace.ModelMessage, len(req.Messages))
	copy(msgs, req.Messages)
	for i, m := range msgs {
		changed := false
		var nextBlocks []trace.Block
		for j, b := range m.Content {
			if b.Type != trace.BlockMedia {
				if changed {
					nextBlocks = append(nextBlocks, b)
				}
				continue
			}
			adapted, mod := adaptMediaBlock(b, protocol, compat)
			if mod {
				if !changed {
					changed = true
					nextBlocks = make([]trace.Block, 0, len(m.Content))
					nextBlocks = append(nextBlocks, m.Content[:j]...)
				}
				nextBlocks = append(nextBlocks, adapted)
			} else if changed {
				nextBlocks = append(nextBlocks, b)
			}
		}
		if changed {
			msgs[i].Content = nextBlocks
		}
	}
	req.Messages = msgs
	return req
}

func protocolSupportsMediaMIME(protocol, mime string) bool {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime == "" {
		return false
	}
	switch protocol {
	case ProtocolOpenAIChat, ProtocolOpenAIResponses:
		return strings.HasPrefix(mime, "image/")
	case ProtocolAnthropic:
		return strings.HasPrefix(mime, "image/") || mime == "application/pdf"
	case ProtocolGoogleGenAI:
		return strings.HasPrefix(mime, "image/") ||
			strings.HasPrefix(mime, "audio/") ||
			strings.HasPrefix(mime, "video/") ||
			strings.HasPrefix(mime, "text/") ||
			mime == "application/pdf"
	default:
		return strings.HasPrefix(mime, "image/")
	}
}

func omittedMediaBlock(reason, mime, label string, byteLen int, detail string) trace.Block {
	var attrs strings.Builder
	fmt.Fprintf(&attrs, "omitted=%q", reason)
	if mime != "" {
		fmt.Fprintf(&attrs, " mime=%q", mime)
	}
	if label != "" {
		fmt.Fprintf(&attrs, " label=%q", label)
	}
	if byteLen > 0 {
		fmt.Fprintf(&attrs, " bytes=%d", byteLen)
	}
	return trace.Block{
		Type: trace.BlockText,
		Text: fmt.Sprintf("<media %s>%s</media>", attrs.String(), detail),
	}
}

func adaptMediaBlock(b trace.Block, protocol string, compat ResolvedCompat) (trace.Block, bool) {
	mime := strings.ToLower(strings.TrimSpace(b.MediaType))
	rawBytes, decErr := base64.StdEncoding.DecodeString(b.Data)
	byteLen := len(rawBytes)

	if !protocolSupportsMediaMIME(protocol, mime) {
		detail := fmt.Sprintf("Attachment omitted because protocol %s does not accept %s natively.", protocol, mime)
		return omittedMediaBlock("unsupported_mime", mime, b.Label, byteLen, detail), true
	}

	if !strings.HasPrefix(mime, "image/") {
		if compat.MaxImageBytes > 0 && decErr == nil && byteLen > compat.MaxImageBytes {
			detail := fmt.Sprintf("Attachment omitted because %d bytes exceeds the %d byte limit for %s.", byteLen, compat.MaxImageBytes, protocol)
			return omittedMediaBlock("exceeds_max_bytes", mime, b.Label, byteLen, detail), true
		}
		return b, false
	}

	if decErr != nil || len(rawBytes) == 0 {
		return b, false
	}

	maxEdge := compat.MaxImageEdge
	maxBytes := compat.MaxImageBytes

	// Fast header-only check: avoid full pixel decode when the image already satisfies limits.
	cfg, _, cfgErr := image.DecodeConfig(bytes.NewReader(rawBytes))
	overEdge := cfgErr == nil && maxEdge > 0 && (cfg.Width > maxEdge || cfg.Height > maxEdge)
	overBytes := maxBytes > 0 && len(rawBytes) > maxBytes
	if !overEdge && !overBytes {
		return b, false
	}

	img, format, err := image.Decode(bytes.NewReader(rawBytes))
	if err != nil {
		// Unrecognized format (e.g., WebP): pass through if within byte budget, else degrade explicitly.
		if !overBytes {
			return b, false
		}
		detail := fmt.Sprintf("Image omitted because %s (%d bytes) exceeds the %d byte limit and cannot be transcoded natively.", mime, byteLen, maxBytes)
		return omittedMediaBlock("exceeds_max_bytes", mime, b.Label, byteLen, detail), true
	}

	cur := img
	if maxEdge > 0 {
		cur = downscaleToMaxEdge(cur, maxEdge)
	}

	outBytes, outMIME, ok := encodeImageWithinBudget(cur, format, maxBytes)
	if !ok {
		detail := fmt.Sprintf("Image omitted because it could not be compressed within the %d byte limit for %s.", maxBytes, protocol)
		return omittedMediaBlock("exceeds_max_bytes", mime, b.Label, byteLen, detail), true
	}

	b.MediaType = outMIME
	b.Data = base64.StdEncoding.EncodeToString(outBytes)
	return b, true
}

func downscaleToMaxEdge(src image.Image, maxEdge int) image.Image {
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 || maxEdge <= 0 || (w <= maxEdge && h <= maxEdge) {
		return src
	}
	var dstW, dstH int
	if w >= h {
		dstW = maxEdge
		dstH = max(1, (h*maxEdge+w/2)/w)
	} else {
		dstH = maxEdge
		dstW = max(1, (w*maxEdge+h/2)/h)
	}
	return resizeBilinear(src, dstW, dstH)
}

func sampleNRGBA(src image.Image, nrgba *image.NRGBA, x, y int) (r, g, b, a float64) {
	if nrgba != nil {
		off := nrgba.PixOffset(x, y)
		return float64(nrgba.Pix[off]), float64(nrgba.Pix[off+1]), float64(nrgba.Pix[off+2]), float64(nrgba.Pix[off+3])
	}
	rr, gg, bb, aa := src.At(x, y).RGBA()
	if aa == 0 {
		return 0, 0, 0, 0
	}
	if aa == 0xffff {
		return float64(rr >> 8), float64(gg >> 8), float64(bb >> 8), 255
	}
	return float64((rr*0xffff)/aa) / 257.0, float64((gg*0xffff)/aa) / 257.0, float64((bb*0xffff)/aa) / 257.0, float64(aa >> 8)
}

func resizeBilinear(src image.Image, dstW, dstH int) *image.NRGBA {
	sb := src.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	if dstW <= 0 || dstH <= 0 || srcW <= 0 || srcH <= 0 {
		return dst
	}
	nrgba, _ := src.(*image.NRGBA)
	xScale := float64(srcW) / float64(dstW)
	yScale := float64(srcH) / float64(dstH)

	for y := 0; y < dstH; y++ {
		sy := (float64(y)+0.5)*yScale - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y0 >= srcH-1 {
			y0, y1 = srcH-1, srcH-1
		}
		wy := sy - float64(y0)
		rowOff := y * dst.Stride
		for x := 0; x < dstW; x++ {
			sx := (float64(x)+0.5)*xScale - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x0 >= srcW-1 {
				x0, x1 = srcW-1, srcW-1
			}
			wx := sx - float64(x0)

			r00, g00, b00, a00 := sampleNRGBA(src, nrgba, sb.Min.X+x0, sb.Min.Y+y0)
			r10, g10, b10, a10 := sampleNRGBA(src, nrgba, sb.Min.X+x1, sb.Min.Y+y0)
			r01, g01, b01, a01 := sampleNRGBA(src, nrgba, sb.Min.X+x0, sb.Min.Y+y1)
			r11, g11, b11, a11 := sampleNRGBA(src, nrgba, sb.Min.X+x1, sb.Min.Y+y1)

			w00 := (1 - wx) * (1 - wy)
			w10 := wx * (1 - wy)
			w01 := (1 - wx) * wy
			w11 := wx * wy

			off := rowOff + x*4
			dst.Pix[off] = clampByte(r00*w00 + r10*w10 + r01*w01 + r11*w11)
			dst.Pix[off+1] = clampByte(g00*w00 + g10*w10 + g01*w01 + g11*w11)
			dst.Pix[off+2] = clampByte(b00*w00 + b10*w10 + b01*w01 + b11*w11)
			dst.Pix[off+3] = clampByte(a00*w00 + a10*w10 + a01*w01 + a11*w11)
		}
	}
	return dst
}

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v + 0.5)
}

func encodeImageWithinBudget(img image.Image, origFormat string, maxBytes int) ([]byte, string, bool) {
	// Preserve PNG format when input was PNG and encoded PNG fits the byte budget.
	if origFormat == "png" {
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err == nil {
			if maxBytes <= 0 || buf.Len() <= maxBytes {
				return buf.Bytes(), "image/png", true
			}
		}
	}

	cur := img
	for scaleAttempt := 0; scaleAttempt < 6; scaleAttempt++ {
		for _, q := range []int{85, 72, 58} {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, cur, &jpeg.Options{Quality: q}); err == nil {
				if maxBytes <= 0 || buf.Len() <= maxBytes {
					return buf.Bytes(), "image/jpeg", true
				}
			}
		}
		b := cur.Bounds()
		nextEdge := max(1, (max(b.Dx(), b.Dy())*3)/4)
		if nextEdge >= max(b.Dx(), b.Dy()) {
			break
		}
		cur = downscaleToMaxEdge(cur, nextEdge)
	}
	return nil, "", false
}
