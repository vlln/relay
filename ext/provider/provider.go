// Package provider implements thin, direct vendor HTTP/SSE streaming adapters
// for Anthropic Messages, OpenAI Chat Completions, OpenAI Responses, and Google Gemini.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"relay/ext/store"
	"relay/internal/profile"
	"relay/internal/trace"
	"relay/pkg/relay"
)

const (
	ProtocolAnthropic       = "anthropic"
	ProtocolOpenAIChat      = "openai_chat"
	ProtocolOpenAIResponses = "openai_responses"
	ProtocolGoogleGenAI     = "google_genai"
)

type Delta = relay.Delta
type ActionResult = relay.ActionResult

// HTTPError preserves the upstream HTTP status code and unwraps to a classified
// relay.ProviderError so Layer 0 remains completely HTTP-agnostic.
type HTTPError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("provider HTTP %d: %s", e.StatusCode, e.Body)
}

func (e *HTTPError) Unwrap() error {
	code, retryable := "provider_error", false
	switch {
	case e.StatusCode == 429:
		code, retryable = "rate_limit", true
	case e.StatusCode == 401 || e.StatusCode == 403:
		code, retryable = "auth_error", false
	case e.StatusCode == 408 || e.StatusCode == 409 || e.StatusCode >= 500:
		code, retryable = "upstream_error", true
	case e.StatusCode >= 400 && e.StatusCode < 500:
		code, retryable = "invalid_request", false
	}
	var retryMs int
	if retryable && e.RetryAfter > 0 {
		retryMs = int(e.RetryAfter.Milliseconds())
	}
	return &relay.ProviderError{Code: code, Message: e.Error(), Retryable: retryable, RetryAfterMs: retryMs}
}

// TransportConfig holds Layer 1 HTTP/SSE transport settings decoded from a profile's
// raw manifest JSON (supporting both flat provider.*/options.timeout_ms and top-level transport.*).
type TransportConfig struct {
	Protocol            string            `json:"protocol,omitempty"`
	BaseURL             string            `json:"base_url,omitempty"`
	APIKeyEnv           string            `json:"api_key_env,omitempty"`
	Headers             map[string]string `json:"headers,omitempty"`
	TimeoutMs           int               `json:"timeout_ms,omitempty"`
	StreamIdleTimeoutMs int               `json:"stream_idle_timeout_ms,omitempty"`
	Compat              *CompatConfig     `json:"compat,omitempty"`
}

// ParseTransport extracts HTTP transport fields from raw manifest.json bytes.
func ParseTransport(rawManifest []byte) TransportConfig {
	if len(rawManifest) == 0 {
		return TransportConfig{}
	}
	var env struct {
		Provider TransportConfig `json:"provider"`
		Options  struct {
			TimeoutMs           int `json:"timeout_ms"`
			StreamIdleTimeoutMs int `json:"stream_idle_timeout_ms"`
		} `json:"options"`
		Transport *TransportConfig `json:"transport"`
	}
	if err := json.Unmarshal(rawManifest, &env); err != nil {
		return TransportConfig{}
	}
	cfg := env.Provider
	if env.Options.TimeoutMs > 0 {
		cfg.TimeoutMs = env.Options.TimeoutMs
	}
	if env.Options.StreamIdleTimeoutMs > 0 {
		cfg.StreamIdleTimeoutMs = env.Options.StreamIdleTimeoutMs
	}
	if env.Transport != nil {
		if env.Transport.Protocol != "" {
			cfg.Protocol = env.Transport.Protocol
		}
		if env.Transport.BaseURL != "" {
			cfg.BaseURL = env.Transport.BaseURL
		}
		if env.Transport.APIKeyEnv != "" {
			cfg.APIKeyEnv = env.Transport.APIKeyEnv
		}
		if len(env.Transport.Headers) > 0 {
			cfg.Headers = env.Transport.Headers
		}
		if env.Transport.TimeoutMs > 0 {
			cfg.TimeoutMs = env.Transport.TimeoutMs
		}
		if env.Transport.StreamIdleTimeoutMs > 0 {
			cfg.StreamIdleTimeoutMs = env.Transport.StreamIdleTimeoutMs
		}
		if env.Transport.Compat != nil {
			cfg.Compat = env.Transport.Compat
		}
	}
	return cfg
}

type Client struct {
	cfg            TransportConfig
	http           *http.Client
	headerTimeout  time.Duration
	promptCacheKey string
}

// ClientOption customizes an HTTP/SSE provider Client.
type ClientOption func(*Client)

// WithTransport injects a custom http.RoundTripper (e.g. key rotation, auth, proxies).
// When rt is an *http.Transport with no ResponseHeaderTimeout, a clone is used so the
// profile's configured header timeout is preserved.
func WithTransport(rt http.RoundTripper) ClientOption {
	return func(c *Client) {
		if rt == nil {
			return
		}
		if tr, ok := rt.(*http.Transport); ok && tr.ResponseHeaderTimeout == 0 && c.headerTimeout > 0 {
			cloned := tr.Clone()
			cloned.ResponseHeaderTimeout = c.headerTimeout
			c.http = &http.Client{Transport: cloned}
			return
		}
		c.http = &http.Client{Transport: rt}
	}
}

// WithHTTPClient injects a custom *http.Client.
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.http = hc
		}
	}
}

// WithPromptCacheKey sets a session-scoped cache affinity key (used by OpenAI's
// prompt_cache_key to maximize prefix cache hits across turns in the same session).
func WithPromptCacheKey(key string) ClientOption {
	return func(c *Client) {
		c.promptCacheKey = strings.TrimSpace(key)
	}
}

func NewClient(prof *profile.EffectiveProfile, opts ...ClientOption) *Client {
	return NewClientWithTransport(ParseTransport(prof.RawManifest), opts...)
}

func NewClientWithTransport(cfg TransportConfig, opts ...ClientOption) *Client {
	timeout := 120 * time.Second
	if cfg.TimeoutMs > 0 {
		timeout = time.Duration(cfg.TimeoutMs) * time.Millisecond
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = timeout
	c := &Client{
		cfg:           cfg,
		http:          &http.Client{Transport: tr},
		headerTimeout: timeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

func validateHTTPConfig(cfg TransportConfig) error {
	switch cfg.Protocol {
	case ProtocolAnthropic, ProtocolOpenAIChat, ProtocolOpenAIResponses, ProtocolGoogleGenAI:
	default:
		return fmt.Errorf("unsupported provider protocol %q", cfg.Protocol)
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return fmt.Errorf("provider.base_url is required")
	}
	return nil
}

// NewClientFromProfileDir loads a frozen EffectiveProfile directory and constructs
// the matching Layer 1 HTTP/SSE StreamProvider.
func NewClientFromProfileDir(profileDir string, opts ...ClientOption) (*Client, error) {
	prof, err := store.LoadProfile(profileDir)
	if err != nil {
		return nil, err
	}
	cfg := ParseTransport(prof.RawManifest)
	if err := validateHTTPConfig(cfg); err != nil {
		return nil, err
	}
	return NewClientWithTransport(cfg, opts...), nil
}

func (c *Client) apiKey() string {
	if c.cfg.APIKeyEnv == "" {
		return ""
	}
	return os.Getenv(c.cfg.APIKeyEnv)
}

func (c *Client) resolvedPromptCacheKey(compat ResolvedCompat, req trace.ModelRequest) string {
	if !compat.PromptCaching {
		return ""
	}
	if compat.PromptCacheKey != "" {
		return compat.PromptCacheKey
	}
	if !compat.IsOpenAIOfficial {
		return ""
	}
	if c.promptCacheKey != "" {
		return c.promptCacheKey
	}
	return "relay-" + shortIDHash(req.Model+"\x00"+req.System)
}

func (c *Client) streamIdleTimeout(req trace.ModelRequest) time.Duration {
	if c.cfg.StreamIdleTimeoutMs > 0 {
		return time.Duration(c.cfg.StreamIdleTimeoutMs) * time.Millisecond
	}
	if req.Options.Reasoning != nil && (req.Options.Reasoning.Enabled || strings.EqualFold(req.Options.Reasoning.Effort, "high")) {
		return 240 * time.Second
	}
	return 120 * time.Second
}

func (c *Client) Stream(ctx context.Context, req trace.ModelRequest, onDelta func(Delta)) (ActionResult, error) {
	if err := validateHTTPConfig(c.cfg); err != nil {
		return ActionResult{}, err
	}
	req = PrepareRequestMedia(req, c.cfg.Protocol, ResolveCompat(c.cfg.Protocol, c.cfg.BaseURL, req.Model, c.cfg.Compat))
	switch c.cfg.Protocol {
	case ProtocolAnthropic:
		return c.streamAnthropic(ctx, req, onDelta)
	case ProtocolOpenAIChat:
		return c.streamOpenAIChat(ctx, req, onDelta)
	case ProtocolOpenAIResponses:
		return c.streamOpenAIResponses(ctx, req, onDelta)
	case ProtocolGoogleGenAI:
		return c.streamGoogleGenAI(ctx, req, onDelta)
	default:
		return ActionResult{}, fmt.Errorf("unsupported protocol %q", c.cfg.Protocol)
	}
}

func (c *Client) doStreamPost(ctx context.Context, endpoint string, body any, headers map[string]string) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	base := strings.TrimRight(c.cfg.BaseURL, "/")
	if strings.HasSuffix(base, "/v1") && strings.HasPrefix(endpoint, "/v1/") {
		endpoint = strings.TrimPrefix(endpoint, "/v1")
	} else if strings.HasSuffix(base, "/v1beta") && strings.HasPrefix(endpoint, "/v1beta/") {
		endpoint = strings.TrimPrefix(endpoint, "/v1beta")
	}
	url := base + endpoint
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		if v != "" {
			httpReq.Header.Set(k, v)
		}
	}
	// User-configured manifest provider.headers take precedence over built-in defaults.
	for k, v := range c.cfg.Headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(errBody)), RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	return resp, nil
}

// readSSEWithIdleTimeout wraps readSSE with a per-chunk idle watchdog so stalled
// HTTP/2 streams cannot hang a session indefinitely.
func readSSEWithIdleTimeout(ctx context.Context, body io.ReadCloser, idleTimeout time.Duration, onEvent func(eventType, data string) error) error {
	if idleTimeout <= 0 {
		return readSSE(body, onEvent)
	}
	var timedOut atomic.Bool
	timer := time.AfterFunc(idleTimeout, func() {
		timedOut.Store(true)
		_ = body.Close()
	})
	defer timer.Stop()

	wr := &idleResetReader{r: body, timer: timer, idle: idleTimeout}
	err := readSSE(wr, onEvent)
	if timedOut.Load() && ctx.Err() == nil {
		return &relay.ProviderError{
			Code:      "upstream_error",
			Message:   fmt.Sprintf("stream idle timeout after %s", idleTimeout),
			Retryable: true,
		}
	}
	return err
}

type idleResetReader struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (ir *idleResetReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if n > 0 {
		ir.timer.Reset(ir.idle)
	}
	return n, err
}

// readSSE streams SSE data events from r, invoking onEvent(eventType, data).
// Returns io.ErrUnexpectedEOF if the underlying connection errors mid-stream.
func readSSE(r io.Reader, onEvent func(eventType, data string) error) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var eventType string
	var dataLines []string

	flush := func() error {
		if len(dataLines) == 0 {
			eventType = ""
			return nil
		}
		data := strings.Join(dataLines, "\n")
		ev := eventType
		eventType = ""
		dataLines = nil
		return onEvent(ev, data)
	}

	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "" {
				if ferr := flush(); ferr != nil {
					return ferr
				}
			} else if strings.HasPrefix(trimmed, "event:") {
				eventType = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			} else if strings.HasPrefix(trimmed, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")))
			}
		}
		if err != nil {
			if err == io.EOF {
				if ferr := flush(); ferr != nil {
					return ferr
				}
				return nil
			}
			return fmt.Errorf("stream read error: %w", err)
		}
	}
}

func emitDelta(cb func(Delta), idx int, blockType, text string) {
	if cb != nil && text != "" {
		cb(Delta{BlockIndex: idx, BlockType: blockType, Text: text})
	}
}

func emitToolDelta(cb func(Delta), idx int, toolUseID, toolName, argsDelta string) {
	if cb != nil && (argsDelta != "" || toolName != "") {
		cb(Delta{BlockIndex: idx, BlockType: trace.BlockToolUse, Text: argsDelta, ToolUseID: toolUseID, ToolName: toolName})
	}
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs > 0 {
			return min(time.Duration(secs), 86400) * time.Second
		}
		return 0
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return min(d, 24*time.Hour)
		}
	}
	return 0
}

func setResponseID(res *ActionResult, id string) {
	if id == "" {
		return
	}
	if res.Opaque == nil {
		res.Opaque = map[string]string{}
	}
	res.Opaque["response_id"] = id
}

func isJSONResponse(resp *http.Response) bool {
	return strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json")
}

func decodeJSONObject(proto string, r io.Reader) (map[string]any, []byte, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, nil, fmt.Errorf("%s JSON read: %w", proto, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, nil, fmt.Errorf("%s JSON decode: %w", proto, err)
	}
	return doc, body, nil
}

func firstPositiveInt(m map[string]any, keys ...string) int {
	if m == nil {
		return 0
	}
	for _, k := range keys {
		if v := intFromAny(m[k]); v > 0 {
			return v
		}
	}
	return 0
}
