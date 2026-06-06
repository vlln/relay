package drivers

import (
	"time"

	"relay-provider-gateway/internal/config"
	"relay-provider-gateway/internal/protocol"
)

func requestTimeout(resolved config.Resolved, options protocol.Options) time.Duration {
	if options.TimeoutMs > 0 {
		return time.Duration(options.TimeoutMs) * time.Millisecond
	}
	timeout := time.Duration(resolved.Channel.Defaults.TimeoutSec * float64(time.Second))
	if timeout <= 0 {
		timeout = 600 * time.Second
	}
	return timeout
}

func cacheUsageFromUsage(usage map[string]any) map[string]any {
	if usage == nil {
		return nil
	}
	result := make(map[string]any)
	if details, _ := usage["prompt_tokens_details"].(map[string]any); details != nil {
		for _, key := range []string{"cached_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
			if value, ok := details[key]; ok {
				result[key] = value
			}
		}
	}
	for _, key := range []string{"cache_creation_input_tokens", "cache_read_input_tokens"} {
		if value, ok := usage[key]; ok {
			result[key] = value
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}
