package relay

import (
	"strconv"
	"strings"

	"github.com/llm-proxy/config"
)

// ApplyParamOverride applies parameter override rules to a request body map.
// Paths use dot notation and may traverse nested objects and array elements,
// e.g. "generationConfig.temperature" or "messages.0.content".
func ApplyParamOverride(body map[string]any, rules []config.ParamOverrideRule) map[string]any {
	if len(rules) == 0 || body == nil {
		return body
	}

	for _, rule := range rules {
		path := splitOverridePath(rule.Path)
		if len(path) == 0 {
			continue
		}
		switch rule.Mode {
		case "set":
			setOverridePath(body, path, rule.Value)
		case "delete":
			deleteOverridePath(body, path)
		case "prepend":
			if rv, ok := rule.Value.(string); ok {
				transformOverrideString(body, path, func(s string) string { return rv + s })
			}
		case "append":
			if rv, ok := rule.Value.(string); ok {
				transformOverrideString(body, path, func(s string) string { return s + rv })
			}
		}
	}

	return body
}

func splitOverridePath(path string) []string {
	parts := strings.Split(path, ".")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}

func setOverridePath(container any, path []string, value any) {
	if len(path) == 0 {
		return
	}
	switch node := container.(type) {
	case map[string]any:
		if len(path) == 1 {
			node[path[0]] = value
			return
		}
		next, exists := node[path[0]]
		if !exists || next == nil {
			next = map[string]any{}
			node[path[0]] = next
		}
		setOverridePath(next, path[1:], value)
	case []any:
		idx, err := strconv.Atoi(path[0])
		if err != nil || idx < 0 || idx >= len(node) {
			return
		}
		if len(path) == 1 {
			node[idx] = value
			return
		}
		setOverridePath(node[idx], path[1:], value)
	}
}

func deleteOverridePath(container any, path []string) {
	if len(path) == 0 {
		return
	}
	switch node := container.(type) {
	case map[string]any:
		if len(path) == 1 {
			delete(node, path[0])
			return
		}
		if next, ok := node[path[0]]; ok {
			deleteOverridePath(next, path[1:])
		}
	case []any:
		idx, err := strconv.Atoi(path[0])
		if err != nil || idx < 0 || idx >= len(node) {
			return
		}
		if len(path) == 1 {
			return
		}
		deleteOverridePath(node[idx], path[1:])
	}
}

func transformOverrideString(container any, path []string, fn func(string) string) {
	if len(path) == 0 {
		return
	}
	switch node := container.(type) {
	case map[string]any:
		key := path[0]
		if len(path) == 1 {
			if s, ok := node[key].(string); ok {
				node[key] = fn(s)
			} else if _, exists := node[key]; !exists {
				node[key] = fn("")
			}
			return
		}
		if next, ok := node[key]; ok {
			transformOverrideString(next, path[1:], fn)
		}
	case []any:
		idx, err := strconv.Atoi(path[0])
		if err != nil || idx < 0 || idx >= len(node) {
			return
		}
		if len(path) == 1 {
			if s, ok := node[idx].(string); ok {
				node[idx] = fn(s)
			}
			return
		}
		transformOverrideString(node[idx], path[1:], fn)
	}
}
