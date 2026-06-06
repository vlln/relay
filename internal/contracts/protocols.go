package contracts

import "context"

// ProviderProtocol is the dependency-inversion boundary for LLM provider backends.
// Concrete implementations include GatewayProvider (calls the global provider gateway).
type ProviderProtocol interface {
	// BuildRequest assembles a ProviderRequest from the current session context.
	BuildRequest() (*ProviderRequest, error)

	// NextResponse sends a payload (or nil for a new turn) to the provider and
	// returns the structured response with content blocks and metadata.
	NextResponse(ctx context.Context, payload *ProviderRequest) (*ProviderResponse, error)

	// Generate sends a caller-constructed payload to the provider without reading
	// or mutating session context.
	Generate(ctx context.Context, payload *ProviderRequest) (*ProviderResponse, error)

	// ModelMetadata returns model-facing metadata from the provider gateway.
	ModelMetadata(model string) (ModelMetadata, error)
}

// EgressSink abstracts all kernel output I/O so the engine is decoupled from
// display formatting and transport concerns.
type EgressSink interface {
	OnEvent(event map[string]any)
	Flush()
}
