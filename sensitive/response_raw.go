package sensitive

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
)

// processRawResponse handles complete non-SSE responses. Valid JSON is
// transformed recursively so numeric values and JSON structure are never
// altered; other payloads are processed as plain text.
func (s *Session) processRawResponse(body []byte) []byte {
	if s == nil || s.eng == nil || len(body) == 0 {
		return body
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err == nil {
			var extra any
			if err2 := dec.Decode(&extra); err2 == io.EOF {
				nv, changed := s.processResponseJSONValue(v, "")
				if !changed {
					return body
				}
				if out, err := marshalJSONNoEscape(nv); err == nil {
					return out
				}
			}
		}
	}
	out := string(body)
	if s.FilterResponse {
		if filtered, _ := s.eng.filterTextOneWay(out, s); filtered != out {
			out = filtered
		}
	}
	if s.RestoreResponse && s.Vault != nil {
		out = s.Vault.restoreTokens(out)
	}
	return []byte(out)
}

func (s *Session) processResponseJSONValue(v any, key string) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		changed := false
		for _, k := range keys {
			nv, ch := s.processResponseJSONValue(x[k], k)
			if ch {
				x[k] = nv
				changed = true
			}
		}
		return x, changed
	case []any:
		changed := false
		for i, item := range x {
			nv, ch := s.processResponseJSONValue(item, key)
			if ch {
				x[i] = nv
				changed = true
			}
		}
		return x, changed
	case string:
		out, ch := s.processResponseString(x, key)
		return out, ch
	default:
		return v, false
	}
}

func (s *Session) processResponseString(val, key string) (string, bool) {
	if val == "" {
		return val, false
	}
	out := val
	changed := false
	if s.FilterResponse {
		if entity, ok := sensitiveKeyType(key); ok && s.eng.keyEntityEnabled(entity) {
			if !isPlaceholderValue(val) {
				out = "[REDACTED_" + string(entity) + "]"
				s.record("response", entity, 1)
				changed = true
			}
		} else if !isStructuralKey(key) {
			if filtered, n := s.eng.filterTextOneWay(out, s); filtered != out {
				out = filtered
				changed = changed || n > 0
			}
		}
	}
	if s.RestoreResponse && s.Vault != nil {
		if restored := s.Vault.restoreTokens(out); restored != out {
			out = restored
			changed = true
		}
	}
	return out, changed
}
