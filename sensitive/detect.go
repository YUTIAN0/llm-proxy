package sensitive

import (
	"regexp"
	"strings"
)

var restoreTokenRegexp = regexp.MustCompile(`\[REDACTED_[A-Z][A-Z0-9_]*_\d+\]`)

var (
	keyNormReplacer   = strings.NewReplacer("_", "", "-", "", " ", "")
	opaqueKeyReplacer = strings.NewReplacer("_", "", "-", "")
)

// sensitiveKeyType classifies JSON keys that conventionally hold credentials.
func sensitiveKeyType(key string) (EntityType, bool) {
	norm := strings.ToLower(strings.TrimSpace(key))
	norm = keyNormReplacer.Replace(norm)
	if norm == "" {
		return "", false
	}
	if strings.HasSuffix(norm, "tokens") || strings.HasSuffix(norm, "tokenizer") ||
		strings.HasSuffix(norm, "tokencount") || strings.HasSuffix(norm, "tokenlimit") {
		return "", false
	}
	// Password-like keys (allow prefixes/suffixes such as db_password,
	// newPassword or password_confirmation), excluding metadata fields.
	if norm == "pwd" || norm == "pass" ||
		strings.Contains(norm, "password") || strings.Contains(norm, "passwd") ||
		strings.Contains(norm, "passcode") || strings.Contains(norm, "passphrase") ||
		strings.Contains(norm, "密码") || strings.Contains(norm, "口令") {
		if !isPasswordMetadataKey(norm) {
			return EntityPassword, true
		}
	}
	switch norm {
	case "authorization", "proxyauthorization", "cookie", "setcookie",
		"secret", "clientsecret", "secretkey", "secretaccesskey",
		"apikey", "xapikey", "accesskey", "accesskeyid", "privatekey",
		"token", "accesstoken", "authtoken", "refreshtoken", "idtoken",
		"sessiontoken", "sessionid", "bearer", "credential", "credentials":
		return EntitySecret, true
	}
	// PII-like keys (also lets numeric scalar values be filtered by key).
	switch norm {
	case "email", "mail", "emailaddress", "邮箱", "电子邮箱", "邮件地址":
		return EntityEmail, true
	case "phone", "mobile", "telephone", "tel", "phonenumber", "mobilephone",
		"手机", "手机号", "手机号码", "电话号码", "联系电话":
		return EntityPhone, true
	case "idcard", "idcardnumber", "identitycard", "身份证", "身份证号", "身份证号码":
		return EntityIDCard, true
	case "creditcard", "creditcardnumber", "cardnumber", "bankcard",
		"银行卡", "银行卡号", "信用卡", "信用卡号":
		return EntityCreditCard, true
	case "iban":
		return EntityIBAN, true
	}
	if strings.HasSuffix(norm, "token") || strings.HasSuffix(norm, "secret") ||
		strings.HasSuffix(norm, "apikey") || strings.HasSuffix(norm, "accesskey") ||
		strings.HasSuffix(norm, "privatekey") || strings.HasSuffix(norm, "credential") {
		return EntitySecret, true
	}
	return "", false
}

var passwordMetadataSuffixes = []string{
	"policy", "type", "hint", "length", "minlength", "maxlength",
	"expire", "expiry", "expiresat", "changedat", "updatedat", "createdat",
	"required", "enabled", "strength", "complexity", "regex", "pattern",
	"charset", "algorithm", "iterations", "format", "field", "placeholder",
	"autocomplete", "visibility", "toggle", "reseturl", "resetlink", "prompt",
}

func isPasswordMetadataKey(norm string) bool {
	for _, suffix := range passwordMetadataSuffixes {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

var structuralKeys = map[string]bool{
	"model":                true,
	"role":                 true,
	"type":                 true,
	"id":                   true,
	"object":               true,
	"tool_call_id":         true,
	"call_id":              true,
	"item_id":              true,
	"response_id":          true,
	"previous_response_id": true,
	"previous_item_id":     true,
	"status":               true,
	"format":               true,
	"mime_type":            true,
	"media_type":           true,
	"encoding":             true,
	"finish_reason":        true,
	"stop_reason":          true,
	"service_tier":         true,
	"tool_choice":          true,
	"function_call_id":     true,
	"event":                true,
	"event_type":           true,
}

func isStructuralKey(key string) bool {
	return structuralKeys[strings.ToLower(key)]
}

// isJSONTextKey reports fields whose string value is JSON-encoded (tool call
// arguments or partial JSON fragments) and should be filtered as JSON.
func isJSONTextKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "arguments", "partial_json":
		return true
	}
	return false
}

func (e *Engine) keyEntityEnabled(entity EntityType) bool {
	if e == nil {
		return false
	}
	switch entity {
	case EntityPassword:
		return e.cfg.Password
	case EntitySecret, EntityAPIKey, EntityJWT, EntityPrivateKey:
		return e.cfg.Secrets
	case EntityEmail, EntityPhone, EntityCreditCard, EntityIDCard, EntityIBAN:
		return e.cfg.PII
	}
	return true
}

// applySpans replaces detected spans in s. When vault is non-nil and mode is
// token, originals are stored in the vault and replaced with stable tokens.
// Otherwise spans are replaced one-way with [REDACTED_<TYPE>].
func applySpans(s string, spans []Span, vault *Vault, session *Session, kind string) (string, int, error) {
	if len(spans) == 0 {
		return s, 0, nil
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	changed := 0
	for _, sp := range spans {
		if sp.Start < last || sp.End > len(s) {
			continue
		}
		orig := s[sp.Start:sp.End]
		var replacement string
		if sp.Mode == "redact" || vault == nil {
			replacement = "[REDACTED_" + string(sp.Type) + "]"
		} else {
			tok, err := vault.TokenFor(sp.Type, orig)
			if err != nil {
				return "", changed, err
			}
			replacement = tok
		}
		b.WriteString(s[last:sp.Start])
		b.WriteString(replacement)
		last = sp.End
		changed++
		if session != nil {
			session.record(kind, sp.Type, 1)
		}
	}
	if changed == 0 {
		return s, 0, nil
	}
	b.WriteString(s[last:])
	return b.String(), changed, nil
}

// filterTextOneWay redacts all detected entities in s without storing them.
func (e *Engine) filterTextOneWay(s string, session *Session) (string, int) {
	if e == nil || s == "" {
		return s, 0
	}
	spans := e.collectSpans(s)
	if len(spans) == 0 {
		return s, 0
	}
	out, n, err := applySpans(s, spans, nil, session, "response")
	if err != nil {
		return s, 0
	}
	return out, n
}

// RedactForLog performs one-way redaction for log output. It never writes to
// any vault or persistent storage.
func (s *Session) RedactForLog(text string) string {
	if s == nil || s.eng == nil || !s.RedactLogs || text == "" {
		return text
	}
	spans := s.eng.collectSpans(text)
	if len(spans) == 0 {
		return text
	}
	out, n, err := applySpans(text, spans, nil, s, "log")
	if err != nil {
		return text
	}
	_ = n
	return out
}

// RedactText is a stateless one-way redaction helper for logs.
func (e *Engine) RedactText(text string) string {
	if e == nil || text == "" {
		return text
	}
	spans := e.collectSpans(text)
	if len(spans) == 0 {
		return text
	}
	out, _, err := applySpans(text, spans, nil, nil, "log")
	if err != nil {
		return text
	}
	return out
}
