package relay

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
)

// extractClientAPIKey reads an API key from the supported client headers.
func extractClientAPIKey(c *gin.Context) string {
	key := c.GetHeader("X-API-Key")
	if key == "" {
		key = c.GetHeader("x-api-key")
	}
	if key == "" {
		auth := strings.TrimSpace(c.GetHeader("Authorization"))
		if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
			key = strings.TrimSpace(auth[7:])
		}
	}
	if key == "" {
		key = c.GetHeader("X-Goog-Api-Key")
	}
	if key == "" {
		key = c.GetHeader("x-goog-api-key")
	}
	return key
}

func paramOverrideRules() []config.ParamOverrideRule {
	if cfg := currentConfig(); cfg != nil {
		return cfg.ParamOverride
	}
	return nil
}

// resolvePathFormat derives the client-side conversion format and default channel
// from the request path.
func resolvePathFormat(path string) (string, *config.ChannelConfig) {
	switch {
	case strings.HasSuffix(path, "/messages") && !strings.Contains(path, "/v1/chat/"):
		return "claude", channel.GetDefault()
	case strings.Contains(path, "/models/") && (strings.Contains(path, ":generateContent") || strings.Contains(path, ":streamGenerateContent")):
		return "gemini_to_openai", channel.GetDefault()
	case strings.HasPrefix(path, "/v1/responses/compact"):
		return "responses_compact", channel.GetDefault()
	case strings.HasPrefix(path, "/v1/responses"):
		return "responses", channel.GetDefault()
	default:
		return "", channel.GetDefault()
	}
}

// selectAdaptor picks the conversion adaptor for a request. An explicit
// adaptor override wins; otherwise non-"openai" channel formats select the
// named conversion, while "openai" (or empty) keeps the client-derived format.
func selectAdaptor(clientFormat, channelFormat string, mode int) Adaptor {
	if channelFormat != "" && channelFormat != "openai" {
		return GetAdaptorByFormat(channelFormat, mode)
	}
	return GetAdaptorByFormat(clientFormat, mode)
}

// parseModelThinkingSuffix extracts thinking level from model name suffix.
// Model names ending with "-thinking" get reasoning set to "high".
// Model names ending with "-nothinking" get reasoning set to "none".
// Returns the base model name and the thinking level (empty string if no suffix).
func parseModelThinkingSuffix(model string) (string, string) {
	if model == "" {
		return model, ""
	}
	if strings.HasSuffix(model, "-thinking") {
		return strings.TrimSuffix(model, "-thinking"), "high"
	}
	if strings.HasSuffix(model, "-nothinking") {
		return strings.TrimSuffix(model, "-nothinking"), "none"
	}
	return model, ""
}
