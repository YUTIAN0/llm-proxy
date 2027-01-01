package relay

import (
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
)

// resolveUpstreamModel resolves the model to send upstream, honoring a
// per-request fallback override while preserving the client's original model.
func resolveUpstreamModel(info *RelayInfo, model string) string {
	if info != nil && info.UpstreamModelOverride != "" {
		return channel.ResolveModelAlias(info.UpstreamModelOverride)
	}
	return channel.ResolveModelAlias(model)
}

func setOriginModel(info *RelayInfo, model string) {
	if info == nil {
		return
	}
	if info.OriginModel == "" && model != "" && model != "unknown" {
		info.OriginModel = model
	}
}

// applyChannelUpstreamInfo sets channel connection details without clobbering
// an upstream API key already selected from a channel key pool.
func applyChannelUpstreamInfo(info *RelayInfo, ch *config.ChannelConfig) {
	if info == nil || ch == nil {
		return
	}
	if info.APIKey == "" {
		info.APIKey = ch.APIKey
	}
	info.BaseURL = ch.BaseURL
	info.ChannelName = ch.Name
	info.CustomHeaders = ch.Headers
}
