package sensitive

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/llm-proxy/config"
)

// ErrVaultLimit is returned when the request vault exceeds configured limits.
var ErrVaultLimit = errors.New("sensitive filter limit exceeded")

type EntityType string

const (
	EntityPassword   EntityType = "PASSWORD"
	EntitySecret     EntityType = "SECRET"
	EntityAPIKey     EntityType = "API_KEY"
	EntityJWT        EntityType = "JWT"
	EntityPrivateKey EntityType = "PRIVATE_KEY"
	EntityEmail      EntityType = "EMAIL"
	EntityPhone      EntityType = "PHONE"
	EntityCreditCard EntityType = "CREDIT_CARD"
	EntityIDCard     EntityType = "ID_CARD"
	EntityIBAN       EntityType = "IBAN"
)

type Span struct {
	Start        int // start of the sensitive value to replace
	End          int // end of the sensitive value to replace
	ContextStart int // start of the full regex match including keyword context
	Type         EntityType
	Mode         string // "token" (default) or "redact"
	Priority     int
}

type compiledCustom struct {
	entity  EntityType
	re      *regexp.Regexp
	replace string
}

// Engine is an immutable compiled snapshot of the sensitive filter config.
type Engine struct {
	cfg    config.SensitiveFilterResolved
	custom []compiledCustom
	rules  []regexRule
}

// NewEngine compiles the sensitive filter configuration. It returns (nil, nil)
// when the feature is disabled in the configuration.
func NewEngine(raw config.SensitiveFilterConfig) (*Engine, error) {
	resolved := raw.Resolved()
	if !resolved.Enabled {
		return nil, nil
	}
	e := &Engine{cfg: resolved}
	if resolved.Password {
		e.rules = append(e.rules, passwordRules...)
	}
	if resolved.Secrets {
		e.rules = append(e.rules, secretRules...)
	}
	if resolved.PII {
		e.rules = append(e.rules, piiRules...)
	}
	if resolved.HighEntropy {
		e.rules = append(e.rules, highEntropyRule)
	}
	seen := make(map[string]bool, len(resolved.Custom))
	for _, cr := range resolved.Custom {
		name := sanitizeTypeName(cr.Name)
		if customRuleNumericSuffixRegex.MatchString(name) {
			return nil, fmt.Errorf("sensitive custom rule %q: name must not end with _<digits> (conflicts with token format)", cr.Name)
		}
		if seen[name] {
			return nil, fmt.Errorf("sensitive custom rule %q: duplicate rule name", cr.Name)
		}
		seen[name] = true
		re, err := regexp.Compile(cr.Pattern)
		if err != nil {
			return nil, fmt.Errorf("sensitive custom rule %q: %w", cr.Name, err)
		}
		e.custom = append(e.custom, compiledCustom{
			entity:  EntityType("CUSTOM_" + name),
			re:      re,
			replace: cr.Replace,
		})
	}
	return e, nil
}

var customRuleNumericSuffixRegex = regexp.MustCompile(`_[0-9]+$`)

func sanitizeTypeName(name string) string {
	var b strings.Builder
	prevUnderscore := false
	for _, r := range strings.ToUpper(strings.TrimSpace(name)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevUnderscore = false
		} else if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		out = "RULE"
	}
	return out
}

func (e *Engine) Enabled() bool { return e != nil && e.cfg.Enabled }

func (e *Engine) Config() config.SensitiveFilterResolved {
	if e == nil {
		return config.SensitiveFilterResolved{}
	}
	return e.cfg
}

// Session holds per-request vault and policy flags. A request must not share a
// Session with another request.
type Session struct {
	eng *Engine
	mu  sync.Mutex

	Vault           *Vault
	RequestEnabled  bool
	RestoreResponse bool
	FilterResponse  bool
	RedactLogs      bool
	SkippedRequest  bool

	RequestRedacted  int
	ResponseRedacted int
	LogRedacted      int
	byType           map[EntityType]int
}

func (e *Engine) NewSession() *Session {
	if e == nil {
		return nil
	}
	return &Session{
		eng:             e,
		Vault:           newVault(e.cfg.MaxTokens, e.cfg.MaxBytes),
		RequestEnabled:  e.cfg.RequestEnabled,
		RestoreResponse: e.cfg.RestoreResponse,
		FilterResponse:  e.cfg.FilterResponse,
		RedactLogs:      e.cfg.RedactLogs,
	}
}

func (s *Session) Engine() *Engine {
	if s == nil {
		return nil
	}
	return s.eng
}

func (s *Session) record(kind string, entity EntityType, n int) {
	if s == nil || n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "request":
		s.RequestRedacted += n
	case "response":
		s.ResponseRedacted += n
	case "log":
		s.LogRedacted += n
	}
	if s.byType == nil {
		s.byType = make(map[EntityType]int)
	}
	s.byType[entity] += n
}

// Counts returns a copy of per-entity redaction counts.
func (s *Session) Counts() map[EntityType]int {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[EntityType]int, len(s.byType))
	for k, v := range s.byType {
		out[k] = v
	}
	return out
}

func (s *Session) ResponseActive() bool {
	if s == nil {
		return false
	}
	return s.RestoreResponse || s.FilterResponse
}

func isPlaceholderValue(v string) bool {
	t := strings.TrimSpace(v)
	if t == "" {
		return true
	}
	lower := strings.ToLower(t)
	if strings.HasPrefix(t, "${") || strings.HasPrefix(t, "{{") {
		return true
	}
	if strings.HasPrefix(t, "$") && len(t) > 1 {
		// Treat uppercase env-style references such as $DB_PASSWORD as
		// placeholders, but still redact real values like "$ecret123".
		rest := t[1:]
		envLike := rest[0] == '_' || (rest[0] >= 'A' && rest[0] <= 'Z')
		if envLike {
			for i := 0; i < len(rest); i++ {
				c := rest[i]
				if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
					envLike = false
					break
				}
			}
		}
		if envLike {
			return true
		}
	}
	if strings.HasPrefix(lower, "env:") || strings.HasPrefix(lower, "vault:") || strings.HasPrefix(lower, "secret://") {
		return true
	}
	if strings.Contains(lower, "[redacted") || strings.HasPrefix(lower, "redacted") {
		return true
	}
	if strings.Trim(t, "*xX•·") == "" {
		return true
	}
	if strings.HasPrefix(t, "<") && strings.HasSuffix(t, ">") {
		return true
	}
	switch lower {
	case "null", "nil", "none", "true", "false", "undefined", "***", "changeme", "password", "secret":
		return true
	}
	return false
}

var placeholderRegexp = regexp.MustCompile(`\[REDACTED_[A-Z][A-Z0-9_]*(?:_\d+)?\]|\$\{[^}]*\}|\{\{[^}]*\}\}`)

func placeholderSpans(s string) [][2]int {
	matches := placeholderRegexp.FindAllStringIndex(s, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([][2]int, 0, len(matches))
	for _, m := range matches {
		out = append(out, [2]int{m[0], m[1]})
	}
	return out
}

func overlapsSkip(start, end int, skip [][2]int) bool {
	for _, sp := range skip {
		if start < sp[1] && end > sp[0] {
			return true
		}
	}
	return false
}
