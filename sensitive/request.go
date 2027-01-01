package sensitive

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
	"strings"
)

// FilterRequest filters a JSON request body, replacing detected sensitive
// values with vault tokens. Non-JSON or unparseable bodies are returned
// unchanged (compatibility with non-standard requests).
func (s *Session) FilterRequest(body []byte) ([]byte, error) {
	if s == nil || s.eng == nil || !s.RequestEnabled || len(body) == 0 {
		return body, nil
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return body, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		s.SkippedRequest = true
		return body, nil
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		s.SkippedRequest = true
		return body, nil
	}
	switch v.(type) {
	case map[string]any, []any:
	default:
		return body, nil
	}
	nv, changed, err := s.filterJSONValue(v, "")
	if err != nil {
		return nil, err
	}
	if !changed {
		return body, nil
	}
	out, err := marshalJSONNoEscape(nv)
	if err != nil {
		return body, nil
	}
	return out, nil
}

func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func (s *Session) filterJSONValue(v any, key string) (any, bool, error) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		changed := false
		for _, k := range keys {
			nv, ch, err := s.filterJSONValue(x[k], k)
			if err != nil {
				return nil, false, err
			}
			if ch {
				x[k] = nv
				changed = true
			}
		}
		return x, changed, nil
	case []any:
		changed := false
		for i, item := range x {
			nv, ch, err := s.filterJSONValue(item, key)
			if err != nil {
				return nil, false, err
			}
			if ch {
				x[i] = nv
				changed = true
			}
		}
		return x, changed, nil
	case json.Number:
		if entity, ok := sensitiveKeyType(key); ok && s.eng.keyEntityEnabled(entity) {
			str := x.String()
			if isPlaceholderValue(str) {
				return v, false, nil
			}
			tok, err := s.Vault.TokenFor(entity, str)
			if err != nil {
				return nil, false, err
			}
			s.record("request", entity, 1)
			return tok, true, nil
		}
		return v, false, nil
	case string:
		out, ch, err := s.filterStringValue(x, key)
		if err != nil {
			return nil, false, err
		}
		return out, ch, nil
	default:
		return v, false, nil
	}
}

func (s *Session) filterStringValue(val, key string) (string, bool, error) {
	if val == "" {
		return val, false, nil
	}
	if entity, ok := sensitiveKeyType(key); ok && s.eng.keyEntityEnabled(entity) {
		if isPlaceholderValue(val) {
			return val, false, nil
		}
		tok, err := s.Vault.TokenFor(entity, val)
		if err != nil {
			return "", false, err
		}
		s.record("request", entity, 1)
		return tok, true, nil
	}
	if isStructuralKey(key) {
		return val, false, nil
	}
	if isJSONTextKey(key) {
		out, changed, valid, err := s.filterJSONTextValue(val)
		if err != nil {
			return "", false, err
		}
		if valid {
			return out, changed, nil
		}
	}
	spans := s.eng.collectSpans(val)
	if len(spans) == 0 {
		return val, false, nil
	}
	out, n, err := applySpans(val, spans, s.Vault, s, "request")
	if err != nil {
		return "", false, err
	}
	return out, n > 0, nil
}

// filterJSONTextValue filters a JSON-encoded string field (tool call
// arguments / partial JSON) structurally so replacements never corrupt JSON.
func (s *Session) filterJSONTextValue(val string) (string, bool, bool, error) {
	trimmed := strings.TrimSpace(val)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return val, false, false, nil
	}
	dec := json.NewDecoder(strings.NewReader(val))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return val, false, false, nil
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return val, false, false, nil
	}
	switch v.(type) {
	case map[string]any, []any:
	default:
		return val, false, false, nil
	}
	nv, changed, err := s.filterJSONValue(v, "")
	if err != nil {
		return "", false, false, err
	}
	if !changed {
		return val, false, true, nil
	}
	out, err := marshalJSONNoEscape(nv)
	if err != nil {
		return val, false, true, nil
	}
	return string(out), true, true, nil
}
