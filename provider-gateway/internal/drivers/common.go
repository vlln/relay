package drivers

import (
	"fmt"
	"os"

	"relay-provider-gateway/internal/config"
)

func channelAPIKey(channel config.Channel) (string, error) {
	apiKey := channel.APIKey
	if apiKey == "" && channel.APIKeyEnv != "" {
		apiKey = os.Getenv(channel.APIKeyEnv)
	}
	if apiKey == "" {
		return "", fmt.Errorf("missing API key for channel")
	}
	return apiKey, nil
}
