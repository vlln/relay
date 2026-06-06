package protocol

type Envelope struct {
	Type    string   `json:"type"`
	Request *Request `json:"request,omitempty"`
	Model   string   `json:"model,omitempty"`
}

type Request struct {
	Model    string           `json:"model"`
	System   string           `json:"system,omitempty"`
	Messages []ContextMessage `json:"messages,omitempty"`
	Tools    []ToolDefinition `json:"tools,omitempty"`
	Options  Options          `json:"options,omitempty"`
}

type Options struct {
	MaxTokens       int            `json:"maxTokens,omitempty"`
	Sampling        Sampling       `json:"sampling,omitempty"`
	Reasoning       Reasoning      `json:"reasoning,omitempty"`
	CacheRetention  string         `json:"cacheRetention,omitempty"`
	SessionID       string         `json:"sessionId,omitempty"`
	TimeoutMs       int            `json:"timeoutMs,omitempty"`
	MaxRetries      int            `json:"maxRetries,omitempty"`
	ToolChoice      map[string]any `json:"toolChoice,omitempty"`
	ResponseFormat  map[string]any `json:"responseFormat,omitempty"`
	ProviderOptions map[string]any `json:"providerOptions,omitempty"`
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

type ContextMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
	Approval    string         `json:"approval,omitempty"`
}

type Event map[string]any

func ErrorEvent(code, message string) Event {
	return Event{"type": "error", "code": code, "error": message}
}

type ModelMetadata struct {
	Type                     string   `json:"type"`
	Model                    string   `json:"model"`
	ContextWindow            int      `json:"contextWindow,omitempty"`
	MaxOutputTokens          int      `json:"maxOutputTokens,omitempty"`
	SupportsTools            bool     `json:"supportsTools,omitempty"`
	SupportsReasoning        bool     `json:"supportsReasoning,omitempty"`
	SupportsImages           bool     `json:"supportsImages,omitempty"`
	SupportsPromptCache      bool     `json:"supportsPromptCache,omitempty"`
	SupportedReasoningLevels []string `json:"supportedReasoningLevels,omitempty"`
}
