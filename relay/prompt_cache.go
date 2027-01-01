package relay

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/llm-proxy/config"
)

const anthropicExtendedCacheTTLBeta = "extended-cache-ttl-2025-04-11"

// applyPromptCacheBetaHeader adds the Anthropic beta header required for
// 1-hour prompt cache TTL requests, preserving any existing anthropic-beta
// value.
func applyPromptCacheBetaHeader(req *http.Header, info *RelayInfo) {
	if req == nil || info == nil || !info.PromptCacheExtendedTTL {
		return
	}
	existing := strings.TrimSpace(req.Get("Anthropic-Beta"))
	if existing == "" {
		req.Set("Anthropic-Beta", anthropicExtendedCacheTTLBeta)
		return
	}
	for _, part := range strings.Split(existing, ",") {
		if strings.TrimSpace(part) == anthropicExtendedCacheTTLBeta {
			return
		}
	}
	req.Set("Anthropic-Beta", existing+","+anthropicExtendedCacheTTLBeta)
}

func currentPromptCacheConfig() config.PromptCacheResolved {
	if rt := currentRuntime(); rt != nil {
		return rt.promptCache
	}
	cfg := currentConfig()
	if cfg == nil {
		return (config.PromptCacheConfig{}).Resolved()
	}
	return cfg.PromptCache.Resolved()
}

func promptCacheControl(ttl string) map[string]any {
	cc := map[string]any{"type": "ephemeral"}
	if ttl == "1h" {
		cc["ttl"] = "1h"
	}
	return cc
}

func countCacheControlPoints(v any) int {
	switch x := v.(type) {
	case map[string]any:
		count := 0
		if cc, ok := x["cache_control"].(map[string]any); ok && cc != nil && cc["type"] == "ephemeral" {
			count++
		}
		for _, child := range x {
			count += countCacheControlPoints(child)
		}
		return count
	case []any:
		count := 0
		for _, item := range x {
			count += countCacheControlPoints(item)
		}
		return count
	default:
		return 0
	}
}

// applyPromptCacheToJSON injects Anthropic prompt-cache breakpoints into an
// upstream Claude Messages request body. Explicit client cache_control markers
// are preserved and counted toward max_breakpoints.
func applyPromptCacheToJSON(reqJSON []byte, pc config.PromptCacheResolved) ([]byte, int, error) {
	if !pc.Enabled {
		return reqJSON, 0, nil
	}
	var req map[string]any
	if err := json.Unmarshal(reqJSON, &req); err != nil {
		return reqJSON, 0, nil
	}
	used := countCacheControlPoints(req["system"]) +
		countCacheControlPoints(req["tools"]) +
		countCacheControlPoints(req["messages"])
	remaining := pc.MaxBreakpoints - used
	if remaining <= 0 {
		return reqJSON, 0, nil
	}
	newCC := func() map[string]any { return promptCacheControl(pc.TTL) }
	injected := 0

	if pc.InjectTools && remaining > 0 {
		if blocks, ok := req["tools"].([]any); ok && len(blocks) > 0 {
			if tool, ok := blocks[len(blocks)-1].(map[string]any); ok {
				if cc, exists := tool["cache_control"]; !exists || cc == nil {
					tool["cache_control"] = newCC()
					injected++
					remaining--
				}
			}
		}
	}

	if pc.InjectSystem && remaining > 0 {
		switch system := req["system"].(type) {
		case string:
			if system != "" {
				req["system"] = []any{map[string]any{
					"type":          "text",
					"text":          system,
					"cache_control": newCC(),
				}}
				injected++
				remaining--
			}
		case []any:
			for i := len(system) - 1; i >= 0; i-- {
				block, ok := system[i].(map[string]any)
				if !ok {
					continue
				}
				blockType, _ := block["type"].(string)
				if blockType != "" && blockType != "text" {
					continue
				}
				if cc, exists := block["cache_control"]; !exists || cc == nil {
					block["cache_control"] = newCC()
					injected++
					remaining--
				}
				break
			}
		}
	}

	if pc.InjectMessages && remaining > 0 {
		if messages, ok := req["messages"].([]any); ok && len(messages) > 0 {
			for i := len(messages) - 1; i >= 0 && remaining > 0; i-- {
				msg, ok := messages[i].(map[string]any)
				if !ok {
					continue
				}
				handled := false
				switch content := msg["content"].(type) {
				case string:
					if content == "" {
						continue
					}
					msg["content"] = []any{map[string]any{
						"type":          "text",
						"text":          content,
						"cache_control": newCC(),
					}}
					injected++
					remaining--
					handled = true
				case []any:
					for j := len(content) - 1; j >= 0; j-- {
						block, ok := content[j].(map[string]any)
						if !ok {
							continue
						}
						blockType, _ := block["type"].(string)
						switch blockType {
						case "text", "image", "tool_use", "tool_result", "document":
						default:
							continue
						}
						handled = true
						if cc, exists := block["cache_control"]; !exists || cc == nil {
							block["cache_control"] = newCC()
							injected++
							remaining--
						}
						break
					}
				}
				if handled {
					break
				}
			}
		}
	}

	if injected == 0 {
		return reqJSON, 0, nil
	}
	updated, err := json.Marshal(req)
	if err != nil {
		return reqJSON, 0, err
	}
	return updated, injected, nil
}
