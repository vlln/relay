package drivers

import (
	"fmt"
	"os"
	"strings"

	"relay-provider-gateway/internal/config"
)

func channelAPIKey(resolved config.Resolved) (string, error) {
	channel := resolved.Channel
	credentials := channel.Credentials
	credentialType := strings.TrimSpace(credentials.Type)
	if credentialType == "provider-default" {
		name, ok := config.DefaultCredentialEnv(channel.Provider)
		if !ok {
			return "", fmt.Errorf("model %q channel %q provider %q has no default credential env", resolved.ModelAlias, resolved.ChannelName, channel.Provider)
		}
		credentials.Type = "env"
		credentials.Name = name
	}
	switch credentialType {
	case "env", "provider-default":
		apiKey := os.Getenv(credentials.Name)
		if apiKey == "" {
			return "", fmt.Errorf("model %q channel %q requires credential env %s", resolved.ModelAlias, resolved.ChannelName, credentials.Name)
		}
		return apiKey, nil
	case "inline":
		if credentials.Value == "" {
			return "", fmt.Errorf("model %q channel %q has empty inline credential", resolved.ModelAlias, resolved.ChannelName)
		}
		return credentials.Value, nil
	default:
		return "", fmt.Errorf("model %q channel %q has unsupported credential type %q", resolved.ModelAlias, resolved.ChannelName, credentialType)
	}
}
