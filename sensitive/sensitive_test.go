package sensitive

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/llm-proxy/config"
)

func bp(b bool) *bool { return &b }

func newTestEngine(t *testing.T, mutate func(*config.SensitiveFilterConfig)) *Engine {
	t.Helper()
	cfg := config.SensitiveFilterConfig{Enabled: true}
	if mutate != nil {
		mutate(&cfg)
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if eng == nil {
		t.Fatal("expected enabled engine")
	}
	return eng
}

func TestRequestFilterAndRestore(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	body := `{
		"model":"gpt-4",
		"max_tokens":100,
		"env":"${DB_PASSWORD}",
		"api_key":"my-secret-key",
		"password":"p@ssw0rd!",
		"messages":[{"role":"user","content":"email a@b.com password=SuperSecret123 key sk-abcdefghijklmnopqrstuv"}]
	}`
	filtered, err := sess.FilterRequest([]byte(body))
	if err != nil {
		t.Fatalf("FilterRequest: %v", err)
	}
	text := string(filtered)
	for _, secret := range []string{"my-secret-key", "p@ssw0rd!", "a@b.com", "SuperSecret123", "sk-abcdefghijklmnopqrstuv"} {
		if strings.Contains(text, secret) {
			t.Fatalf("filtered body leaked %q: %s", secret, text)
		}
	}
	for _, want := range []string{`"model":"gpt-4"`, `"max_tokens":100`, `"${DB_PASSWORD}"`, "[REDACTED_PASSWORD_", "[REDACTED_SECRET_", "[REDACTED_EMAIL_"} {
		if !strings.Contains(text, want) {
			t.Fatalf("filtered body missing %q: %s", want, text)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal(filtered, &parsed); err != nil {
		t.Fatalf("filtered body is not valid JSON: %v", err)
	}
	if sess.Vault.Len() == 0 {
		t.Fatal("expected vault entries")
	}

	// Response containing a request token and a new email.
	tokMatch := regexp.MustCompile(`\[REDACTED_PASSWORD_\d+\]`).FindString(text)
	if tokMatch == "" {
		t.Fatalf("no password token in %s", text)
	}
	proc := sess.NewResponseProcessor(false)
	if proc == nil {
		t.Fatal("expected response processor")
	}
	resp := `{"content":"echo ` + tokMatch + ` and new@example.com"}`
	out := append(proc.Feed([]byte(resp)), proc.Flush()...)
	got := string(out)
	orig, ok := sess.Vault.Lookup(tokMatch)
	if !ok {
		t.Fatalf("token %s missing from vault", tokMatch)
	}
	if !strings.Contains(got, orig) || strings.Contains(got, tokMatch) {
		t.Fatalf("token %s was not restored to %q: %s", tokMatch, orig, got)
	}
	if !strings.Contains(got, "SuperSecret123") && !strings.Contains(got, "p@ssw0rd!") {
		t.Fatalf("no request secret restored: %s", got)
	}
	if strings.Contains(got, "new@example.com") || !strings.Contains(got, "[REDACTED_EMAIL]") {
		t.Fatalf("new email was not one-way filtered: %s", got)
	}
}

func TestNonStandardRequestUnchanged(t *testing.T) {
	eng := newTestEngine(t, nil)
	cases := [][]byte{
		[]byte(`{"password":`),
		[]byte(`not json at all password=secret123`),
		[]byte(`{"foo":1} trailing`),
		[]byte(`   `),
	}
	for _, body := range cases {
		sess := eng.NewSession()
		out, err := sess.FilterRequest(body)
		if err != nil {
			t.Fatalf("FilterRequest(%q) error: %v", body, err)
		}
		if string(out) != string(body) {
			t.Fatalf("non-standard body changed: got %q want %q", out, body)
		}
	}
	// Valid JSON without sensitive data is preserved byte-for-byte.
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	sess := eng.NewSession()
	out, err := sess.FilterRequest(body)
	if err != nil || string(out) != string(body) {
		t.Fatalf("harmless request changed: %q err=%v", out, err)
	}
}

func TestVaultLimitsAndReuse(t *testing.T) {
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Limits.MaxTokens = 1
	})
	sess := eng.NewSession()
	_, err := sess.FilterRequest([]byte(`{"password":"one","api_key":"two"}`))
	if err == nil || !errors.Is(err, ErrVaultLimit) {
		t.Fatalf("expected vault limit error, got %v", err)
	}

	// Same entity and same value must reuse the existing token.
	eng2 := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Limits.MaxTokens = 1
	})
	sess2 := eng2.NewSession()
	out, err := sess2.FilterRequest([]byte(`{"password":"same","new_password":"same"}`))
	if err != nil {
		t.Fatalf("reused token should not exceed limit: %v", err)
	}
	var parsed map[string]string
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["password"] != parsed["new_password"] || !strings.HasPrefix(parsed["password"], "[REDACTED_PASSWORD_") {
		t.Fatalf("expected reused password token, got %v", parsed)
	}
	if sess2.Vault.Len() != 1 {
		t.Fatalf("vault len = %d, want 1", sess2.Vault.Len())
	}

	// Byte limit.
	eng3 := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Limits.MaxBytes = 4
	})
	sess3 := eng3.NewSession()
	_, err = sess3.FilterRequest([]byte(`{"password":"longer-than-four"}`))
	if err == nil || !errors.Is(err, ErrVaultLimit) {
		t.Fatalf("expected byte limit error, got %v", err)
	}
}

func TestRuleTogglesAndCustomRules(t *testing.T) {
	// Password disabled: password field stays, secret field is filtered.
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Rules.Password = bp(false)
	})
	sess := eng.NewSession()
	out, err := sess.FilterRequest([]byte(`{"password":"secret1","api_key":"secret2"}`))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	_ = json.Unmarshal(out, &m)
	if m["password"] != "secret1" {
		t.Fatalf("password should be untouched when disabled: %v", m)
	}
	if !strings.HasPrefix(m["api_key"], "[REDACTED_SECRET_") {
		t.Fatalf("api_key should be tokenized: %v", m)
	}

	// Custom rule: token mode (reversible) and redact mode (one-way).
	engCustom := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Rules.Custom = []config.SensitiveCustomRuleConfig{
			{Name: "INTERNAL_TOKEN", Pattern: `corp_[A-Za-z0-9]{8,}`, Replace: "token"},
			{Name: "corp-id", Pattern: `CORP-\d{6}`, Replace: "redact"},
		}
	})
	sess = engCustom.NewSession()
	out, err = sess.FilterRequest([]byte(`{"a":"corp_ABCD1234","b":"CORP-123456"}`))
	if err != nil {
		t.Fatal(err)
	}
	var cm map[string]string
	_ = json.Unmarshal(out, &cm)
	if !strings.HasPrefix(cm["a"], "[REDACTED_CUSTOM_INTERNAL_TOKEN_") {
		t.Fatalf("custom token rule failed: %v", cm)
	}
	if cm["b"] != "[REDACTED_CUSTOM_CORP_ID]" {
		t.Fatalf("custom redact rule failed: %v", cm)
	}
	if sess.Vault.Len() != 1 {
		t.Fatalf("redact rule must not consume vault entries: %d", sess.Vault.Len())
	}

	// High entropy is opt-in.
	high := "aZ9kLm2QpX7rT4vW8yB3nC6fH1jD5sG0"
	engNoEntropy := newTestEngine(t, nil)
	sess = engNoEntropy.NewSession()
	out, _ = sess.FilterRequest([]byte(`{"blob":"` + high + `"}`))
	if !strings.Contains(string(out), high) {
		t.Fatalf("high entropy should be off by default: %s", out)
	}
	engEntropy := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Rules.HighEntropy = bp(true)
	})
	sess = engEntropy.NewSession()
	out, err = sess.FilterRequest([]byte(`{"blob":"` + high + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), high) {
		t.Fatalf("high entropy should be redacted when enabled: %s", out)
	}
}

func TestPIIEntityDetection(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	body := `{"text":"mail a@b.com phone 13812345678 us 415-555-2671 id 11010519491231002X card 4111111111111111 iban GB82WEST12345698765432"}`
	out, err := sess.FilterRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	for _, secret := range []string{"a@b.com", "13812345678", "415-555-2671", "11010519491231002X", "4111111111111111", "GB82WEST12345698765432"} {
		if strings.Contains(text, secret) {
			t.Fatalf("PII leaked %q: %s", secret, text)
		}
	}
	for _, token := range []string{"[REDACTED_EMAIL_", "[REDACTED_PHONE_", "[REDACTED_ID_CARD_", "[REDACTED_CREDIT_CARD_", "[REDACTED_IBAN_"} {
		if !strings.Contains(text, token) {
			t.Fatalf("missing %s in %s", token, text)
		}
	}
	// Invalid ID/card/IBAN must not be redacted.
	bad := `{"text":"id 110105194912310021 card 4111111111111112 iban GB82WEST12345698765433"}`
	sess2 := eng.NewSession()
	out2, _ := sess2.FilterRequest([]byte(bad))
	if string(out2) != bad {
		t.Fatalf("invalid PII should not be redacted: %s", out2)
	}
}

func TestLogRedaction(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	raw := `password=SuperSecret123 Authorization: Bearer abcdefghijklmnopqrstuvwx email a@b.com`
	red := sess.RedactForLog(raw)
	for _, secret := range []string{"SuperSecret123", "abcdefghijklmnopqrstuvwx", "a@b.com"} {
		if strings.Contains(red, secret) {
			t.Fatalf("log leaked %q: %s", secret, red)
		}
	}
	if !strings.Contains(red, "[REDACTED_PASSWORD]") || !strings.Contains(red, "[REDACTED_EMAIL]") {
		t.Fatalf("log redaction markers missing: %s", red)
	}
	if sess.Vault.Len() != 0 {
		t.Fatalf("log redaction must not write vault: %d", sess.Vault.Len())
	}
	jsonLog := sess.RedactForLog(`{"api_key":"secretvalue123","password":"p@ss"}`)
	if strings.Contains(jsonLog, "secretvalue123") || strings.Contains(jsonLog, "p@ss") {
		t.Fatalf("json log redaction failed: %s", jsonLog)
	}
	// Disabled redact_logs leaves logs untouched.
	engOff := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Request.RedactLogs = bp(false)
	})
	sessOff := engOff.NewSession()
	if got := sessOff.RedactForLog(raw); got != raw {
		t.Fatalf("redact_logs=false should not redact: %s", got)
	}
}

func TestPasswordVariantKeysAndDollarValues(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	body := `{"password_confirmation":"ConfirmMe123","password_policy":"strong","password_length":12,"newPassword":"$ecretPass!"}`
	out, err := sess.FilterRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(m["password_confirmation"].(string), "[REDACTED_PASSWORD_") {
		t.Fatalf("password_confirmation not tokenized: %v", m)
	}
	if m["password_policy"] != "strong" {
		t.Fatalf("password_policy should be untouched: %v", m)
	}
	if m["password_length"] != float64(12) {
		t.Fatalf("password_length should stay numeric: %v", m)
	}
	if !strings.HasPrefix(m["newPassword"].(string), "[REDACTED_PASSWORD_") {
		t.Fatalf("dollar-prefixed password value should be tokenized: %v", m)
	}
	// Env references must remain untouched.
	sess2 := eng.NewSession()
	envBody := `{"password":"$DB_PASSWORD","api_key":"${API_KEY}"}`
	out2, err := sess2.FilterRequest([]byte(envBody))
	if err != nil {
		t.Fatal(err)
	}
	if string(out2) != envBody {
		t.Fatalf("env references changed: %s", out2)
	}
}

func TestDisabledEngine(t *testing.T) {
	eng, err := NewEngine(config.SensitiveFilterConfig{Enabled: false})
	if err != nil || eng != nil {
		t.Fatalf("disabled engine = %v, %v", eng, err)
	}
}
