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

func TestCustomRuleNameValidation(t *testing.T) {
	cases := []struct {
		name  string
		rules []config.SensitiveCustomRuleConfig
		want  string
	}{
		{"numeric suffix", []config.SensitiveCustomRuleConfig{{Name: "FOO_1", Pattern: "x"}}, "must not end with _<digits>"},
		{"normalized numeric suffix", []config.SensitiveCustomRuleConfig{{Name: "FOO-1", Pattern: "x"}}, "must not end with _<digits>"},
		{"duplicate normalized", []config.SensitiveCustomRuleConfig{{Name: "A", Pattern: "a"}, {Name: "A_", Pattern: "b"}}, "duplicate rule name"},
	}
	for _, tc := range cases {
		_, err := NewEngine(config.SensitiveFilterConfig{
			Enabled: true,
			Rules:   config.SensitiveRulesConfig{Custom: tc.rules},
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err=%v want containing %q", tc.name, err, tc.want)
		}
	}
}

func TestShortAssignmentValuesDetected(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	body := `{"messages":[{"role":"user","content":"password=abc secret=xyz password=null secret=true"}]}`
	out, err := sess.FilterRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	for _, leak := range []string{"password=abc", "secret=xyz"} {
		if strings.Contains(text, leak) {
			t.Fatalf("short credential %q leaked: %s", leak, text)
		}
	}
	for _, want := range []string{"password=[REDACTED_PASSWORD_", "secret=[REDACTED_SECRET_", "password=null", "secret=true"} {
		if !strings.Contains(text, want) {
			t.Fatalf("filtered body missing %q: %s", want, text)
		}
	}
}

func TestNumericSensitiveFieldsFiltering(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	body := `{"model":"m","id":123456,"max_tokens":100,"password":123456,"api_key":987654,"phone":13812345678,"usage":{"total_tokens":10},"messages":[{"role":"user","content":"hi"}]}`
	out, err := sess.FilterRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("filtered request invalid JSON: %v: %s", err, out)
	}
	assertNumber := func(key, want string) {
		t.Helper()
		n, ok := m[key].(json.Number)
		if !ok || n.String() != want {
			t.Fatalf("%s should stay number %s, got %#v", key, want, m[key])
		}
	}
	assertNumber("id", "123456")
	assertNumber("max_tokens", "100")
	usage := m["usage"].(map[string]any)
	if n, ok := usage["total_tokens"].(json.Number); !ok || n.String() != "10" {
		t.Fatalf("usage.total_tokens should stay number: %#v", usage["total_tokens"])
	}
	for key, prefix := range map[string]string{
		"password": "[REDACTED_PASSWORD_",
		"api_key":  "[REDACTED_SECRET_",
		"phone":    "[REDACTED_PHONE_",
	} {
		v, ok := m[key].(string)
		if !ok || !strings.HasPrefix(v, prefix) {
			t.Fatalf("%s should be tokenized, got %#v", key, m[key])
		}
	}

	respSess := eng.NewSession()
	resp := `{"id":42,"usage":{"prompt_tokens":3},"password":123456,"api_key":987654,"phone":13812345678,"content":"hello"}`
	proc := respSess.NewResponseProcessor(false)
	respOut := append(proc.Feed([]byte(resp)), proc.Flush()...)
	rdec := json.NewDecoder(strings.NewReader(string(respOut)))
	rdec.UseNumber()
	var rm map[string]any
	if err := rdec.Decode(&rm); err != nil {
		t.Fatalf("filtered response invalid JSON: %v: %s", err, respOut)
	}
	if n, ok := rm["id"].(json.Number); !ok || n.String() != "42" {
		t.Fatalf("response id should stay number: %#v", rm["id"])
	}
	rUsage := rm["usage"].(map[string]any)
	if n, ok := rUsage["prompt_tokens"].(json.Number); !ok || n.String() != "3" {
		t.Fatalf("response usage should stay number: %#v", rUsage["prompt_tokens"])
	}
	for key, want := range map[string]string{
		"password": "[REDACTED_PASSWORD]",
		"api_key":  "[REDACTED_SECRET]",
		"phone":    "[REDACTED_PHONE]",
	} {
		if rm[key] != want {
			t.Fatalf("response %s = %#v, want %q", key, rm[key], want)
		}
	}
}

func TestDeterministicTokenNumbering(t *testing.T) {
	reqBody := []byte(`{"model":"m","ctx":{"pwd":"secret-c","password":"secret-a","passcode":"secret-b"}}`)
	want := map[string]string{
		"passcode": "[REDACTED_PASSWORD_1]",
		"password": "[REDACTED_PASSWORD_2]",
		"pwd":      "[REDACTED_PASSWORD_3]",
	}
	for i := 0; i < 25; i++ {
		eng := newTestEngine(t, nil)
		sess := eng.NewSession()
		out, err := sess.FilterRequest(reqBody)
		if err != nil {
			t.Fatalf("FilterRequest: %v", err)
		}
		var parsed struct {
			Ctx map[string]string `json:"ctx"`
		}
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("invalid request JSON %s: %v", out, err)
		}
		for k, v := range want {
			if parsed.Ctx[k] != v {
				t.Fatalf("request key %s = %q, want %q", k, parsed.Ctx[k], v)
			}
		}
	}
}

func TestDeterministicSSEFlushOrder(t *testing.T) {
	eng := newTestEngine(t, nil)
	event := "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"thinking\":\"think[REDACTED_EMAIL_\",\"text\":\"hello[REDACTED_EMAIL_\"}}\n\n"
	stop := "data: {\"type\":\"message_stop\"}\n\n"
	for i := 0; i < 25; i++ {
		sess := eng.NewSession()
		proc := sess.NewResponseProcessor(true)
		out := append(proc.Feed([]byte(event)), proc.Feed([]byte(stop))...)
		out = append(out, proc.Flush()...)
		textFlush := strings.Index(string(out), `"text":"hello[REDACTED_EMAIL_"`)
		thinkFlush := strings.Index(string(out), `"thinking":"think[REDACTED_EMAIL_"`)
		if textFlush < 0 || thinkFlush < 0 {
			t.Fatalf("expected both flushed tails, got: %s", out)
		}
		if textFlush > thinkFlush {
			t.Fatalf("flush order not deterministic (text after thinking): %s", out)
		}
	}
}

func TestToolArgumentsInnerJSONPreserved(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	body := `{"model":"m","messages":[{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"phone\":13812345678,\"email\":\"alice@example.com\",\"password\":\"p@ssw0rd!\",\"note\":\"call 13912345678\"}"}}]}]}`
	out, err := sess.FilterRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var outer map[string]any
	if err := json.Unmarshal(out, &outer); err != nil {
		t.Fatalf("outer request invalid JSON: %v: %s", err, out)
	}
	msgs := outer["messages"].([]any)
	tcs := msgs[0].(map[string]any)["tool_calls"].([]any)
	fn := tcs[0].(map[string]any)["function"].(map[string]any)
	argsStr := fn["arguments"].(string)
	argsDec := json.NewDecoder(strings.NewReader(argsStr))
	argsDec.UseNumber()
	var args map[string]any
	if err := argsDec.Decode(&args); err != nil {
		t.Fatalf("tool arguments became invalid JSON: %v: %s", err, argsStr)
	}
	for _, leak := range []string{"13812345678", "alice@example.com", "p@ssw0rd!", "13912345678"} {
		if strings.Contains(argsStr, leak) {
			t.Fatalf("tool arguments leaked %q: %s", leak, argsStr)
		}
	}
	phoneTok, _ := args["phone"].(string)
	emailTok, _ := args["email"].(string)
	passTok, _ := args["password"].(string)
	note, _ := args["note"].(string)
	if !strings.HasPrefix(phoneTok, "[REDACTED_PHONE_") ||
		!strings.HasPrefix(emailTok, "[REDACTED_EMAIL_") ||
		!strings.HasPrefix(passTok, "[REDACTED_PASSWORD_") ||
		!strings.Contains(note, "[REDACTED_PHONE_") {
		t.Fatalf("unexpected tokenized arguments: %#v", args)
	}

	newArgs := map[string]any{
		"phone":    phoneTok,
		"password": passTok,
		"email":    "new@example.com",
		"backup":   map[string]any{"phone": int64(13912345678)},
	}
	newArgsJSON, err := json.Marshal(newArgs)
	if err != nil {
		t.Fatal(err)
	}
	respObj := map[string]any{
		"choices": []any{map[string]any{
			"message": map[string]any{
				"tool_calls": []any{map[string]any{
					"function": map[string]any{"arguments": string(newArgsJSON)},
				}},
			},
		}},
	}
	respBytes, err := json.Marshal(respObj)
	if err != nil {
		t.Fatal(err)
	}
	proc := sess.NewResponseProcessor(false)
	respOut := append(proc.Feed(respBytes), proc.Flush()...)
	for _, leak := range []string{"new@example.com", "13912345678"} {
		if strings.Contains(string(respOut), leak) {
			t.Fatalf("response leaked %q: %s", leak, respOut)
		}
	}
	var respOuter map[string]any
	if err := json.Unmarshal(respOut, &respOuter); err != nil {
		t.Fatalf("outer response invalid JSON: %v: %s", err, respOut)
	}
	choices := respOuter["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	tcs = msg["tool_calls"].([]any)
	fn = tcs[0].(map[string]any)["function"].(map[string]any)
	respArgsStr := fn["arguments"].(string)
	var respArgs map[string]any
	if err := json.Unmarshal([]byte(respArgsStr), &respArgs); err != nil {
		t.Fatalf("response tool arguments invalid JSON: %v: %s", err, respArgsStr)
	}
	if respArgs["phone"] != "13812345678" || respArgs["password"] != "p@ssw0rd!" {
		t.Fatalf("request tokens not restored in arguments: %#v", respArgs)
	}
	if respArgs["email"] != "[REDACTED_EMAIL]" {
		t.Fatalf("new email in arguments not filtered: %#v", respArgs)
	}
	backup := respArgs["backup"].(map[string]any)
	if backup["phone"] != "[REDACTED_PHONE]" {
		t.Fatalf("numeric phone in arguments not filtered: %#v", backup)
	}
}
