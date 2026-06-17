// Package contracts defines the core data types, error hierarchy, and dependency-inversion
// interfaces that form the boundary between the kernel and external subsystems (provider, tools, I/O).
package contracts

// Provider event type constants for relay's neutral content-block stream grammar.
// Provider implementations translate vendor-specific streams into this grammar
// before frames cross the provider boundary.
const (
	EventMessageStart      = "message_start"
	EventContentBlockStart = "content_block_start"
	EventContentBlockDelta = "content_block_delta"
	EventContentBlockStop  = "content_block_stop"
	EventMessageDelta      = "message_delta"
	EventMessageStop       = "message_stop"
	EventError             = "error"
)

// Kernel event log entry type constants.
const (
	KernelEventTypeSession       = "session"
	KernelEventTypeMessage       = "message"
	KernelEventTypeCompaction    = "compaction"
	KernelEventTypeLeaf          = "leaf"
	KernelEventTypeBranchSummary = "branch_summary"
	KernelEventTypeSessionInfo   = "session_info"
	KernelEventTypeModelChange   = "model_change"
	KernelEventTypeOptionsChange = "model_options_change"
)

// Ingress event type constants (stdin → kernel, JSON mode).
const (
	IngressTypePrompt        = "prompt"
	IngressTypeIngress       = "ingress" // legacy alias for prompt
	IngressTypeSteer         = "steer"
	IngressTypeHistory       = "history"
	IngressTypeReplay        = "replay" // legacy alias for history
	IngressTypeConfigure     = "configure"
	IngressTypeRewind        = "rewind"
	IngressTypeNavigate      = "navigate"
	IngressTypeTree          = "tree"
	IngressTypeEdit          = "edit"
	IngressTypeFork          = "fork"
	IngressTypeAbort         = "abort"
	IngressTypeSessionInfo   = "session_info"
	IngressTypeModelChange   = "model_change"
	IngressTypeOptionsChange = "model_options_change"
)

// Control egress event type constants (kernel → stdout, JSON mode).
const (
	EgressTypeReady           = "ready"
	EgressTypeBusy            = "busy"
	EgressTypeHistoryBatch    = "history_batch"
	EgressTypeHistoryBatchEnd = "history_batch_end"
	EgressTypeTree            = "tree"
	EgressTypeEdit            = "edit"
	EgressTypeFork            = "fork"
)

// ContentBlock represents a single content block in an assistant message.
// Type is "text" or "tool_use".
type ContentBlock struct {
	Type  string         `json:"type"`
	Text  string         `json:"text,omitempty"`
	ID    string         `json:"id,omitempty"`
	Name  string         `json:"name,omitempty"`
	Input map[string]any `json:"input,omitempty"`
}

// ProviderResponse is the structured result returned by NextResponse.
type ProviderResponse struct {
	Content     []ContentBlock `json:"content"`
	Model       string         `json:"model,omitempty"`
	Usage       *Usage         `json:"usage,omitempty"`
	StopReason  string         `json:"stop_reason,omitempty"`
	ResponseID  string         `json:"responseId,omitempty"`
	CacheUsage  map[string]any `json:"cacheUsage,omitempty"`
	Diagnostics map[string]any `json:"diagnostics,omitempty"`
}

// Usage is the provider-normalized token accounting stored on assistant messages.
// totalTokens represents the provider prompt context size when available; otherwise
// it is computed as input + output + cacheRead + cacheWrite.
type Usage struct {
	Input       int            `json:"input,omitempty"`
	Output      int            `json:"output,omitempty"`
	CacheRead   int            `json:"cacheRead,omitempty"`
	CacheWrite  int            `json:"cacheWrite,omitempty"`
	TotalTokens int            `json:"totalTokens,omitempty"`
	Cost        map[string]any `json:"cost,omitempty"`
}

// ToolDefinition describes a tool exposed to the neutral provider contract.
// Parameters is the canonical JSON Schema field. InputSchema is accepted only
// as a legacy authoring/runtime compatibility input and must be normalized away
// before requests cross the provider boundary.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
}

// ContextMessage represents a single message in the neutral provider transcript.
// Assistant messages use content blocks; tool results are role="user" with a
// tool_result content block.
type ContextMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// ProviderRequest is the complete neutral request sent to the provider process.
type ProviderRequest struct {
	System    string           `json:"system"`
	Messages  []ContextMessage `json:"messages"`
	Tools     []ToolDefinition `json:"tools,omitempty"`
	Model     string           `json:"model,omitempty"`
	MaxTokens int              `json:"max_tokens,omitempty"`
	Options   ModelOptions     `json:"options,omitempty"`
}

type ModelMetadata struct {
	Model                    string   `json:"model"`
	ContextWindow            int      `json:"contextWindow,omitempty"`
	MaxOutputTokens          int      `json:"maxOutputTokens,omitempty"`
	SupportsTools            bool     `json:"supportsTools,omitempty"`
	SupportsReasoning        bool     `json:"supportsReasoning,omitempty"`
	SupportsImages           bool     `json:"supportsImages,omitempty"`
	SupportsPromptCache      bool     `json:"supportsPromptCache,omitempty"`
	SupportedReasoningLevels []string `json:"supportedReasoningLevels,omitempty"`
}

// ModelConfig is the agent-facing model selection contract.
type ModelConfig struct {
	Model      string           `json:"model"`
	Options    ModelOptions     `json:"options,omitempty"`
	Compaction CompactionConfig `json:"compaction,omitempty"`
}

// CompactionConfig controls kernel-owned conversation compaction.
type CompactionConfig struct {
	Enabled          bool                   `json:"enabled,omitempty"`
	Model            string                 `json:"model,omitempty"`
	MaxTokens        int                    `json:"maxTokens,omitempty"`
	ReserveTokens    int                    `json:"reserveTokens,omitempty"`
	KeepRecentTokens int                    `json:"keepRecentTokens,omitempty"`
	ContextWindow    int                    `json:"contextWindow,omitempty"`
	PromptFiles      CompactionPromptFiles  `json:"promptFiles,omitempty"`
	Options          CompactionModelOptions `json:"options,omitempty"`
}

type CompactionPromptFiles struct {
	Summary string `json:"summary,omitempty"`
	Handoff string `json:"handoff,omitempty"`
}

type CompactionModelOptions struct {
	Sampling  Sampling  `json:"sampling,omitempty"`
	Reasoning Reasoning `json:"reasoning,omitempty"`
}

// ModelOptions captures model behavior preferences while hiding provider channels.
type ModelOptions struct {
	MaxTokens      int            `json:"maxTokens,omitempty"`
	Sampling       Sampling       `json:"sampling,omitempty"`
	Reasoning      Reasoning      `json:"reasoning,omitempty"`
	CacheRetention string         `json:"cacheRetention,omitempty"`
	TimeoutMs      int            `json:"timeoutMs,omitempty"`
	MaxRetries     int            `json:"maxRetries,omitempty"`
	ToolChoice     map[string]any `json:"toolChoice,omitempty"`
	ResponseFormat map[string]any `json:"responseFormat,omitempty"`
}

type Sampling struct {
	Temperature   *float64 `json:"temperature,omitempty"`
	TopP          *float64 `json:"topP,omitempty"`
	StopSequences []string `json:"stopSequences,omitempty"`
}

type Reasoning struct {
	Enabled      *bool  `json:"enabled,omitempty"`
	Effort       string `json:"effort,omitempty"`
	BudgetTokens int    `json:"budgetTokens,omitempty"`
	Display      string `json:"display,omitempty"`
}

// ProviderEvent is a minimal marker for typed provider response events.
// Concrete events carry additional fields (delta, tool_call, etc.) and are decoded dynamically.
type ProviderEvent struct {
	Type string `json:"type"`
}

// IngressEvent is a structured control message received from stdin in JSON mode.
type IngressEvent struct {
	ID         string       `json:"id,omitempty"`
	Type       string       `json:"type"`
	Content    string       `json:"content,omitempty"`
	Model      string       `json:"model,omitempty"`
	TargetID   string       `json:"targetId,omitempty"`
	EntryID    string       `json:"entryId,omitempty"`
	ToolCallID string       `json:"toolCallId,omitempty"`
	Approved   *bool        `json:"approved,omitempty"`
	Reason     string       `json:"reason,omitempty"`
	Title      string       `json:"title,omitempty"`
	Name       string       `json:"name,omitempty"`
	Options    ModelOptions `json:"options,omitempty"`
	Offset     int          `json:"offset,omitempty"`
	Limit      int          `json:"limit,omitempty"`
	Summarize  bool         `json:"summarize,omitempty"`
}
