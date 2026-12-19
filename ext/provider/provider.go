// Package provider implements thin, direct vendor HTTP/SSE streaming adapters
// for Anthropic Messages, OpenAI Chat Completions, and OpenAI Responses.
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
	Protocol  string            `json:"protocol,omitempty"`
	BaseURL   string            `json:"base_url,omitempty"`
	APIKeyEnv string            `json:"api_key_env,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	TimeoutMs int               `json:"timeout_ms,omitempty"`
}

// ParseTransport extracts HTTP transport fields from raw manifest.json bytes.
func ParseTransport(rawManifest []byte) TransportConfig {
	if len(rawManifest) == 0 {
		return TransportConfig{}
	}
	var env struct {
		Provider  TransportConfig  `json:"provider"`
		Options   struct {
			TimeoutMs int `json:"timeout_ms"`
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
	}
	return cfg
}

type Client struct {
	cfg  TransportConfig
	http *http.Client
}

// ClientOption customizes an HTTP/SSE provider Client.
type ClientOption func(*Client)

// WithTransport injects a custom http.RoundTripper (e.g. key rotation, auth, proxies).
func WithTransport(rt http.RoundTripper) ClientOption {
	return func(c *Client) {
		if rt != nil {
			c.http = &http.Client{Transport: rt}
		}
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
		cfg:  cfg,
		http: &http.Client{Transport: tr},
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
	case ProtocolAnthropic, ProtocolOpenAIChat, ProtocolOpenAIResponses:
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

func (c *Client) Stream(ctx context.Context, req trace.ModelRequest, onDelta func(Delta)) (ActionResult, error) {
	if err := validateHTTPConfig(c.cfg); err != nil {
		return ActionResult{}, err
	}
	switch c.cfg.Protocol {
	case ProtocolAnthropic:
		return c.streamAnthropic(ctx, req, onDelta)
	case ProtocolOpenAIChat:
		return c.streamOpenAIChat(ctx, req, onDelta)
	case ProtocolOpenAIResponses:
		return c.streamOpenAIResponses(ctx, req, onDelta)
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
