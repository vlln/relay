package drivers

import (
	"context"

	"relay-provider-gateway/internal/config"
	"relay-provider-gateway/internal/protocol"
)

type Driver interface {
	Generate(ctx context.Context, resolved config.Resolved, req protocol.Request) ([]protocol.Event, error)
}

func New(name string) (Driver, error) {
	switch name {
	case "fake":
		return Fake{}, nil
	case "anthropic":
		return Anthropic{}, nil
	case "openai-chat":
		return OpenAIChat{}, nil
	case "openai-responses":
		return OpenAIResponses{}, nil
	default:
		return nil, ErrUnsupportedDriver(name)
	}
}

type UnsupportedDriverError struct {
	Name string
}

func ErrUnsupportedDriver(name string) UnsupportedDriverError {
	return UnsupportedDriverError{Name: name}
}

func (e UnsupportedDriverError) Error() string {
	return "unsupported driver: " + e.Name
}
