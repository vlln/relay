package trace

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const defaultBlobCacheBytes = 32 * 1024 * 1024 // 32 MiB bounded cache for immutable verified CAS blobs

type blobCache struct {
	mu       sync.RWMutex
	maxBytes int
	curBytes int
	items    map[string]string
	order    []string
}

func newBlobCache(maxBytes int) *blobCache {
	return &blobCache{maxBytes: maxBytes, items: make(map[string]string)}
}

func (c *blobCache) get(k string) (string, bool) {
	c.mu.RLock()
	v, ok := c.items[k]
	c.mu.RUnlock()
	return v, ok
}

func (c *blobCache) put(k string, v string) {
	if len(v) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.items[k]; exists {
		return
	}
	for c.curBytes+len(v) > c.maxBytes && len(c.order) > 0 {
		evict := c.order[0]
		c.order = c.order[1:]
		if old, ok := c.items[evict]; ok {
			c.curBytes -= len(old)
			delete(c.items, evict)
		}
	}
	c.items[k] = v
	c.order = append(c.order, k)
	c.curBytes += len(v)
}

func (l *Log) externalizeBlockLocked(b *Block) error {
	if b.BlobRef != nil {
		return nil
	}
	var raw []byte
	mediaType := "text/plain"
	switch b.Type {
	case BlockToolResult:
		if len(b.Content) <= l.blobThreshold {
			return nil
		}
		raw = []byte(b.Content)
	case BlockText:
		if len(b.Text) <= l.blobThreshold {
			return nil
		}
		raw = []byte(b.Text)
	case BlockMedia:
		if b.Data == "" {
			return fmt.Errorf("media block requires base64 data or blob_ref")
		}
		decoded, err := base64.StdEncoding.DecodeString(b.Data)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(b.Data)
			if err != nil {
				return fmt.Errorf("decode media base64: %w", err)
			}
		}
		raw = decoded
		if mt := strings.TrimSpace(b.MediaType); mt != "" {
			mediaType = mt
		} else {
			mediaType = "application/octet-stream"
		}
	default:
		return nil
	}
	ref, err := writeBlobAtomic(l.dir, raw, mediaType)
	if err != nil {
		return err
	}
	b.BlobRef = &ref
	switch b.Type {
	case BlockToolResult:
		b.Content = ""
	case BlockText:
		b.Text = ""
	case BlockMedia:
		b.Data = ""
		b.MediaType = ""
	}
	return nil
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// ReadBlob retrieves and verifies the raw bytes of a content-addressed blob from blobs/sha256-<sha256>.
func (l *Log) ReadBlob(sha256Hex string) ([]byte, error) {
	if !isValidSHA256Hex(sha256Hex) {
		return nil, fmt.Errorf("invalid blob sha256 %q", sha256Hex)
	}
	data, err := os.ReadFile(filepath.Join(l.dir, "blobs", "sha256-"+sha256Hex))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != sha256Hex {
		return nil, fmt.Errorf("corrupt blob %s: sha256 mismatch (got %s)", sha256Hex, got)
	}
	return data, nil
}

// ReadBlobStringCached returns immutable CAS blob text from an in-memory bounded cache
// (zero-copy on cache hit), verifying SHA-256 via ReadBlob on the first disk miss.
func (l *Log) ReadBlobStringCached(sha256Hex string) (string, error) {
	if l.blobCache != nil {
		if s, ok := l.blobCache.get(sha256Hex); ok {
			return s, nil
		}
	}
	data, err := l.ReadBlob(sha256Hex)
	if err != nil {
		return "", err
	}
	s := string(data)
	if l.blobCache != nil {
		l.blobCache.put(sha256Hex, s)
	}
	return s, nil
}

// Project projects the active causal path using the bounded immutable CAS blob string cache.

func writeBlobAtomic(sessionDir string, data []byte, mediaType string) (BlobRef, error) {
	sum := sha256.Sum256(data)
	hexHash := hex.EncodeToString(sum[:])
	blobsDir := filepath.Join(sessionDir, "blobs")
	dst := filepath.Join(blobsDir, "sha256-"+hexHash)
	if _, err := os.Stat(dst); os.IsNotExist(err) {
		if err := os.MkdirAll(blobsDir, 0o755); err != nil {
			return BlobRef{}, err
		}
		tmp := dst + ".tmp." + NewID()
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return BlobRef{}, err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return BlobRef{}, err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return BlobRef{}, err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(tmp)
			return BlobRef{}, err
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			// If another writer won a race on the exact same content hash, verify dst exists.
			if _, serr := os.Stat(dst); serr != nil {
				return BlobRef{}, err
			}
		}
	}
	var preview string
	if strings.HasPrefix(mediaType, "text/") {
		preview = previewRunes(string(data), BlobPreviewChars)
	}
	return BlobRef{
		Type:       "blob_ref",
		SHA256:     hexHash,
		MediaType:  mediaType,
		ByteLength: len(data),
		Preview:    preview,
	}, nil
}

func previewRunes(s string, maxRunes int) string {
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}

func linkOrCopyFile(src, dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp." + NewID()
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
