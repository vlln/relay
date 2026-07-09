package contracts

import "context"

// ModelRuntime is the dependency-inversion boundary for LLM model runtimes.
type ModelRuntime interface {
	// Generate sends a caller-constructed payload to the model runtime without reading
	// or mutating session context.
	Generate(ctx context.Context, payload *ModelRequest) (*ModelResponse, error)

	// ModelMetadata returns model-facing metadata from the model runtime.
	ModelMetadata(model string) (ModelMetadata, error)
}

// EgressSink abstracts all kernel output I/O so the engine is decoupled from
// display formatting and transport concerns.
type EgressSink interface {
	OnEvent(event map[string]any)
	Flush()
}
