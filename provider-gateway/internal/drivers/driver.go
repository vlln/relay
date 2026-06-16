package drivers

import (
	"context"

	"relay-provider-gateway/internal/config"
	"relay-provider-gateway/internal/protocol"
)

type Driver interface {
	Generate(ctx context.Context, resolved config.Resolved, req protocol.Request) ([]protocol.Event, error)
}

type EventSink func(protocol.Event) error

type StreamingDriver interface {
	Driver
	GenerateStream(ctx context.Context, resolved config.Resolved, req protocol.Request, emit EventSink) ([]protocol.Event, error)
}

func emitNewEvents(events []protocol.Event, from int, emit EventSink) (int, error) {
	if emit == nil {
		return len(events), nil
	}
	for i := from; i < len(events); i++ {
		if err := emit(events[i]); err != nil {
			return from, err
		}
	}
	return len(events), nil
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
