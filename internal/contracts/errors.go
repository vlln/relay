package contracts

import "fmt"

// RelayKernelError is the base error type for all relay kernel errors.
type RelayKernelError struct {
	Message string
}

func (e *RelayKernelError) Error() string {
	return e.Message
}

// Unwrap returns nil — RelayKernelError is the base of the error hierarchy.
func (e *RelayKernelError) Unwrap() error {
	return nil
}

// IPCError wraps errors from inter-process communication failures.
type IPCError struct {
	RelayKernelError
}

// Unwrap returns the wrapped RelayKernelError for errors.Is / errors.As support.
func (e *IPCError) Unwrap() error {
	return &e.RelayKernelError
}

// IPCTimeoutError indicates an IPC operation exceeded its deadline.
type IPCTimeoutError struct {
	IPCError
}

// Unwrap returns the wrapped IPCError for errors.Is / errors.As support.
func (e *IPCTimeoutError) Unwrap() error {
	return &e.IPCError
}

// IPCDisconnectedError indicates the remote side of an IPC channel closed unexpectedly.
type IPCDisconnectedError struct {
	IPCError
}

// Unwrap returns the wrapped IPCError for errors.Is / errors.As support.
func (e *IPCDisconnectedError) Unwrap() error {
	return &e.IPCError
}

// ModelUnavailableError indicates the model runtime could not be reached.
type ModelUnavailableError struct {
	RelayKernelError
}

// Unwrap returns the wrapped RelayKernelError for errors.Is / errors.As support.
func (e *ModelUnavailableError) Unwrap() error {
	return &e.RelayKernelError
}

// ModelRegistryError indicates an invalid or missing model registry.
type ModelRegistryError struct {
	RelayKernelError
}

// Unwrap returns the wrapped RelayKernelError for errors.Is / errors.As support.
func (e *ModelRegistryError) Unwrap() error {
	return &e.RelayKernelError
}

// NewRelayKernelError creates a base relay kernel error with formatted message.
func NewRelayKernelError(format string, args ...any) *RelayKernelError {
	return &RelayKernelError{Message: fmt.Sprintf(format, args...)}
}

// NewIPCError creates an IPC error.
func NewIPCError(format string, args ...any) *IPCError {
	return &IPCError{RelayKernelError{Message: fmt.Sprintf(format, args...)}}
}

// NewIPCTimeoutError creates an IPC timeout error.
func NewIPCTimeoutError(format string, args ...any) *IPCTimeoutError {
	return &IPCTimeoutError{IPCError{RelayKernelError{Message: fmt.Sprintf(format, args...)}}}
}

// NewIPCDisconnectedError creates an IPC disconnected error.
func NewIPCDisconnectedError(format string, args ...any) *IPCDisconnectedError {
	return &IPCDisconnectedError{IPCError{RelayKernelError{Message: fmt.Sprintf(format, args...)}}}
}

// NewModelUnavailableError creates a model unavailable error.
func NewModelUnavailableError(format string, args ...any) *ModelUnavailableError {
	return &ModelUnavailableError{RelayKernelError{Message: fmt.Sprintf(format, args...)}}
}

// NewModelRegistryError creates a model registry error.
func NewModelRegistryError(format string, args ...any) *ModelRegistryError {
	return &ModelRegistryError{RelayKernelError{Message: fmt.Sprintf(format, args...)}}
}

// ── LLM provider errors ────────────────────────────────────────────────

// LLMRateLimitError indicates the model provider returned a rate-limit (429) response.
// Callers should retry with exponential backoff.
type LLMRateLimitError struct {
	RelayKernelError
	StatusCode int
	RequestID  string
}

func (e *LLMRateLimitError) Unwrap() error {
	return &e.RelayKernelError
}

// LLMServerError indicates the model provider returned a server error (500/502/503/504).
// Callers should retry with exponential backoff.
type LLMServerError struct {
	RelayKernelError
	StatusCode int
	RequestID  string
}

func (e *LLMServerError) Unwrap() error {
	return &e.RelayKernelError
}

// LLMContextOverflowError indicates the request exceeded the model's context window.
// Callers should NOT retry; they should compact context instead.
type LLMContextOverflowError struct {
	RelayKernelError
	StatusCode int
	RequestID  string
}

func (e *LLMContextOverflowError) Unwrap() error {
	return &e.RelayKernelError
}

// LLMConnectionError indicates a network-level failure reaching the model provider.
// Callers should retry with backoff.
type LLMConnectionError struct {
	RelayKernelError
}

func (e *LLMConnectionError) Unwrap() error {
	return &e.RelayKernelError
}

// LLMTimeoutError indicates the model provider request timed out.
// Callers should retry (the provider may recover).
type LLMTimeoutError struct {
	RelayKernelError
}

func (e *LLMTimeoutError) Unwrap() error {
	return &e.RelayKernelError
}

// ── Constructors ────────────────────────────────────────────────────────

func NewLLMRateLimitError(format string, args ...any) *LLMRateLimitError {
	return &LLMRateLimitError{RelayKernelError: RelayKernelError{Message: fmt.Sprintf(format, args...)}}
}

func NewLLMServerError(format string, args ...any) *LLMServerError {
	return &LLMServerError{RelayKernelError: RelayKernelError{Message: fmt.Sprintf(format, args...)}}
}

func NewLLMContextOverflowError(format string, args ...any) *LLMContextOverflowError {
	return &LLMContextOverflowError{RelayKernelError: RelayKernelError{Message: fmt.Sprintf(format, args...)}}
}

func NewLLMConnectionError(format string, args ...any) *LLMConnectionError {
	return &LLMConnectionError{RelayKernelError: RelayKernelError{Message: fmt.Sprintf(format, args...)}}
}

func NewLLMTimeoutError(format string, args ...any) *LLMTimeoutError {
	return &LLMTimeoutError{RelayKernelError: RelayKernelError{Message: fmt.Sprintf(format, args...)}}
}

// IsRetryableLLMError returns true for errors that should be retried.
// LLMContextOverflowError is explicitly NOT retryable — retrying the same oversized
// context will hit the same error.
func IsRetryableLLMError(err error) bool {
	switch err.(type) {
	case *LLMRateLimitError, *LLMServerError, *LLMConnectionError, *LLMTimeoutError:
		return true
	}
	return false
}
