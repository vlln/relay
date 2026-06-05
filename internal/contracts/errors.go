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

// ProviderUnavailableError indicates the provider process could not be reached.
type ProviderUnavailableError struct {
	RelayKernelError
}

// Unwrap returns the wrapped RelayKernelError for errors.Is / errors.As support.
func (e *ProviderUnavailableError) Unwrap() error {
	return &e.RelayKernelError
}

// ProviderManifestError indicates an invalid or missing provider manifest.
type ProviderManifestError struct {
	RelayKernelError
}

// Unwrap returns the wrapped RelayKernelError for errors.Is / errors.As support.
func (e *ProviderManifestError) Unwrap() error {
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

// NewProviderUnavailableError creates a provider unavailable error.
func NewProviderUnavailableError(format string, args ...any) *ProviderUnavailableError {
	return &ProviderUnavailableError{RelayKernelError{Message: fmt.Sprintf(format, args...)}}
}

// NewProviderManifestError creates a provider manifest error.
func NewProviderManifestError(format string, args ...any) *ProviderManifestError {
	return &ProviderManifestError{RelayKernelError{Message: fmt.Sprintf(format, args...)}}
}
