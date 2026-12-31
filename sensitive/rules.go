package sensitive

import (
	"math"
	"regexp"
	"sort"
	"strings"
)

type regexRule struct {
	re       *regexp.Regexp
	group    int
	entity   EntityType
	priority int
	mode     string
	validate func(value string) bool
}

var (
	// Password rules
	rePasswordJSON   = regexp.MustCompile(`(?i)"(?:password|passwd|pwd|passcode|passphrase|user_password|db_password|root_password|密码|口令)"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	rePasswordAssign = regexp.MustCompile("(?i)\\b(?:password|passwd|pwd|passcode|passphrase)\\b\\s*[:=：]\\s*([^\\s\"'`,;，；}\\]\\\\]+)")
	rePasswordCN     = regexp.MustCompile("(?:密码|口令)\\s*(?:是|为|[:：=])\\s*([^\\s，,。；;\"'`\\\\]+)")
	reURLUserInfo    = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^/\s:@]+:)([^@\s/]+)(@)`)

	// Secret rules
	reSecretJSON    = regexp.MustCompile(`(?i)"(?:secret|client_secret|secret_key|api_key|apikey|access_key|access_key_id|access_token|auth_token|refresh_token|id_token|private_key|credentials?|token|authorization|x-api-key)"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	reSecretAssign  = regexp.MustCompile("(?i)\\b(?:secret|client_secret|secret_key|api[_-]?key|access[_-]?key|access[_-]?token|auth[_-]?token|refresh[_-]?token|id[_-]?token|private[_-]?key)\\b\\s*[:=：]\\s*([^\\s\"'`,;，；}\\]\\\\]+)")
	reTokenAssign   = regexp.MustCompile(`(?i)\b(?:token|bearer)\s*[:=：]\s*([A-Za-z0-9._~+/=-]{8,})`)
	reAuthHeader    = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization\s*[:=]\s*["']?(?:bearer|basic|token)\s+)([A-Za-z0-9._~+/=-]{6,})`)
	reXAPIKey       = regexp.MustCompile(`(?i)\bx-api-key\s*[:=]\s*["']?([A-Za-z0-9._~+/=-]{6,})`)
	reBearer        = regexp.MustCompile(`(?i)\bBearer\s+([A-Za-z0-9._~+/=-]{16,})`)
	rePEM           = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	rePEMBegin      = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	reJWT           = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}\b`)
	rePrefixedKey   = regexp.MustCompile(`\b(?:sk-(?:ant-|proj-)?[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|xox[baprs]-[A-Za-z0-9-]{10,}|glpat-[A-Za-z0-9_-]{16,}|npm_[A-Za-z0-9]{16,}|pypi-[A-Za-z0-9_-]{16,}|hf_[A-Za-z0-9]{16,})`)
	reAWSContextual = regexp.MustCompile(`(?i)\baws[_-]?(?:secret[_-]?access[_-]?key|secret[_-]?key|access[_-]?key[_-]?id)\s*[:=]\s*["']?([A-Za-z0-9/+=]{16,})`)

	// PII rules
	reEmail      = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9](?:[A-Za-z0-9\-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9\-]{0,61}[A-Za-z0-9])?)+\b`)
	rePhoneCN    = regexp.MustCompile(`(?:^|[^0-9A-Za-z])(\+?86[-\s]?1[3-9]\d{9})\b`)
	rePhoneCN1   = regexp.MustCompile(`\b(1[3-9]\d{9})\b`)
	rePhoneUS    = regexp.MustCompile(`(?:^|[^0-9A-Za-z])(\(?\d{3}\)?[-.\s]\d{3}[-.\s]\d{4})\b`)
	reIDCard     = regexp.MustCompile(`(?i)\b[1-9]\d{5}(?:18|19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dX]\b`)
	reCreditCard = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	reIBAN       = regexp.MustCompile(`\b[A-Z]{2}\d{2}(?: ?[A-Z0-9]){11,30}\b`)

	// Optional high-entropy rule
	reHighEntropy = regexp.MustCompile(`[A-Za-z0-9+/=_-]{20,}`)
)

var (
	passwordRules = []regexRule{
		{re: rePasswordJSON, group: 1, entity: EntityPassword, priority: 90, validate: validSecretValue},
		{re: reURLUserInfo, group: 2, entity: EntityPassword, priority: 85, validate: validSecretValue},
		{re: rePasswordAssign, group: 1, entity: EntityPassword, priority: 82, validate: validAssignmentValue},
		{re: rePasswordCN, group: 1, entity: EntityPassword, priority: 82, validate: validAssignmentValue},
	}
	secretRules = []regexRule{
		{re: rePEM, group: 0, entity: EntityPrivateKey, priority: 98},
		{re: rePEMBegin, group: 0, entity: EntityPrivateKey, priority: 97},
		{re: reJWT, group: 0, entity: EntityJWT, priority: 96},
		{re: rePrefixedKey, group: 0, entity: EntityAPIKey, priority: 94},
		{re: reSecretJSON, group: 1, entity: EntitySecret, priority: 92, validate: validSecretValue},
		{re: reAWSContextual, group: 1, entity: EntityAPIKey, priority: 92, validate: validSecretValue},
		{re: reAuthHeader, group: 2, entity: EntitySecret, priority: 90, validate: validSecretValue},
		{re: reXAPIKey, group: 1, entity: EntityAPIKey, priority: 90, validate: validSecretValue},
		{re: reBearer, group: 1, entity: EntitySecret, priority: 88, validate: validSecretValue},
		{re: reSecretAssign, group: 1, entity: EntitySecret, priority: 84, validate: validAssignmentValue},
		{re: reTokenAssign, group: 1, entity: EntitySecret, priority: 80, validate: validSecretValue},
	}
	piiRules = []regexRule{
		{re: reEmail, group: 0, entity: EntityEmail, priority: 70},
		{re: reIDCard, group: 0, entity: EntityIDCard, priority: 68, validate: validCNIDCard},
		{re: reIBAN, group: 0, entity: EntityIBAN, priority: 66, validate: validIBAN},
		{re: reCreditCard, group: 0, entity: EntityCreditCard, priority: 64, validate: validCreditCard},
		{re: rePhoneCN, group: 1, entity: EntityPhone, priority: 62},
		{re: rePhoneCN1, group: 1, entity: EntityPhone, priority: 60},
		{re: rePhoneUS, group: 1, entity: EntityPhone, priority: 58},
	}
)

func validSecretValue(v string) bool {
	if isPlaceholderValue(v) {
		return false
	}
	return strings.TrimSpace(v) != ""
}

func validAssignmentValue(v string) bool {
	if !validSecretValue(v) {
		return false
	}
	// Unquoted values are more error-prone; require a minimal length.
	v = strings.TrimSpace(v)
	if len(v) < 4 {
		return false
	}
	return true
}

func validCNIDCard(v string) bool {
	if len(v) != 18 {
		return false
	}
	weights := [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	check := "10X98765432"
	sum := 0
	for i := 0; i < 17; i++ {
		c := v[i]
		if c < '0' || c > '9' {
			return false
		}
		sum += int(c-'0') * weights[i]
	}
	last := v[17]
	if last == 'x' {
		last = 'X'
	}
	return last == check[sum%11]
}

func validCreditCard(v string) bool {
	var digits []byte
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c >= '0' && c <= '9' {
			digits = append(digits, c)
		} else if c != ' ' && c != '-' {
			return false
		}
	}
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	allSame := true
	for i := 1; i < len(digits); i++ {
		if digits[i] != digits[0] {
			allSame = false
			break
		}
	}
	if allSame {
		return false
	}
	sum := 0
	parity := len(digits) % 2
	for i, c := range digits {
		d := int(c - '0')
		if i%2 == parity {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

func validIBAN(v string) bool {
	compact := strings.ReplaceAll(v, " ", "")
	if len(compact) < 15 || len(compact) > 34 {
		return false
	}
	for i := 0; i < len(compact); i++ {
		c := compact[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	rearranged := compact[4:] + compact[:4]
	rem := 0
	for i := 0; i < len(rearranged); i++ {
		c := rearranged[i]
		if c >= '0' && c <= '9' {
			rem = (rem*10 + int(c-'0')) % 97
		} else {
			val := int(c-'A') + 10
			rem = (rem*100 + val) % 97
		}
	}
	return rem == 1
}

func validHighEntropy(v string) bool {
	if len(v) < 20 {
		return false
	}
	var hasLower, hasUpper, hasDigit bool
	freq := make(map[byte]int, 64)
	for i := 0; i < len(v); i++ {
		c := v[i]
		freq[c]++
		switch {
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= '0' && c <= '9':
			hasDigit = true
		}
	}
	classes := 0
	if hasLower {
		classes++
	}
	if hasUpper {
		classes++
	}
	if hasDigit {
		classes++
	}
	if classes < 2 {
		return false
	}
	n := float64(len(v))
	entropy := 0.0
	for _, count := range freq {
		p := float64(count) / n
		entropy -= p * math.Log2(p)
	}
	return entropy >= 4.5
}

func (e *Engine) collectSpans(s string) []Span {
	skip := placeholderSpans(s)
	var rules []regexRule
	if e.cfg.Password {
		rules = append(rules, passwordRules...)
	}
	if e.cfg.Secrets {
		rules = append(rules, secretRules...)
	}
	if e.cfg.PII {
		rules = append(rules, piiRules...)
	}
	if e.cfg.HighEntropy {
		rules = append(rules, regexRule{re: reHighEntropy, group: 0, entity: EntitySecret, priority: 40, validate: validHighEntropy})
	}
	var spans []Span
	for _, rule := range rules {
		spans = appendRuleSpans(spans, s, rule)
	}
	for _, custom := range e.custom {
		for _, m := range custom.re.FindAllStringSubmatchIndex(s, -1) {
			if len(m) < 2 || m[0] < 0 || m[1] <= m[0] {
				continue
			}
			spans = append(spans, Span{
				Start:        m[0],
				End:          m[1],
				ContextStart: m[0],
				Type:         custom.entity,
				Mode:         custom.replace,
				Priority:     100,
			})
		}
	}
	return resolveSpans(spans, s, skip)
}

func appendRuleSpans(spans []Span, s string, rule regexRule) []Span {
	for _, m := range rule.re.FindAllStringSubmatchIndex(s, -1) {
		g := rule.group
		if 2*g+1 >= len(m) {
			continue
		}
		start, end := m[2*g], m[2*g+1]
		if start < 0 || end <= start {
			continue
		}
		val := s[start:end]
		if rule.validate != nil && !rule.validate(val) {
			continue
		}
		mode := rule.mode
		if mode == "" {
			mode = "token"
		}
		spans = append(spans, Span{
			Start:        start,
			End:          end,
			ContextStart: m[0],
			Type:         rule.entity,
			Mode:         mode,
			Priority:     rule.priority,
		})
	}
	return spans
}

func resolveSpans(spans []Span, s string, skip [][2]int) []Span {
	if len(spans) == 0 {
		return nil
	}
	// Drop matches overlapping placeholders/env references or containing nothing useful.
	filtered := spans[:0]
	for _, sp := range spans {
		if sp.Start < 0 || sp.End > len(s) || sp.End <= sp.Start {
			continue
		}
		if overlapsSkip(sp.Start, sp.End, skip) {
			continue
		}
		if sp.Mode != "redact" && isPlaceholderValue(s[sp.Start:sp.End]) {
			continue
		}
		filtered = append(filtered, sp)
	}
	spans = filtered
	if len(spans) == 0 {
		return nil
	}
	sortSpans(spans)
	out := make([]Span, 0, len(spans))
	lastEnd := -1
	for _, sp := range spans {
		if sp.Start < lastEnd {
			continue
		}
		out = append(out, sp)
		lastEnd = sp.End
	}
	return out
}

func sortSpans(spans []Span) {
	sort.Slice(spans, func(i, j int) bool {
		return spanLess(spans[i], spans[j])
	})
}

func spanLess(a, b Span) bool {
	if a.Start != b.Start {
		return a.Start < b.Start
	}
	if a.Priority != b.Priority {
		return a.Priority > b.Priority
	}
	return a.End-a.Start > b.End-b.Start
}
