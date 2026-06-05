package drivers

import (
	"testing"

	"relay-provider-gateway/internal/config"
)

func TestSupportedDriversAreRegistered(t *testing.T) {
	for _, name := range config.SupportedDrivers() {
		if _, err := New(name); err != nil {
			t.Fatalf("driver %q is not registered: %v", name, err)
		}
	}
}
