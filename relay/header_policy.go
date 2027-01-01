package relay

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/config"
)

type headerOpKind int

const (
	headerOpRemove headerOpKind = iota
	headerOpSet
	headerOpReplace
)

type headerOp struct {
	kind        headerOpKind
	header      string
	value       string
	pattern     *regexp.Regexp
	replacement string
}

type headerOps []headerOp

type compiledHeaderRule struct {
	name       string
	agentMatch func(string) bool
	minVersion []int
	maxVersion []int
	hasMin     bool
	hasMax     bool
	action     string
	status     int
	message    string
	ops        headerOps
}

type headerPolicyEngine struct {
	enabled       bool
	defaultAction string
	globalOps     headerOps
	rules         []compiledHeaderRule
}

// headerPolicyDecision is the outcome of evaluating a request's agent identity
// against the configured header policy.
type headerPolicyDecision struct {
	Allowed      bool
	Status       int
	Message      string
	AgentType    string
	AgentVersion string
	ops          headerOps
}

func compileHeaderPolicy(cfg config.HeaderPolicyConfig) *headerPolicyEngine {
	if !cfg.Enabled {
		return nil
	}
	engine := &headerPolicyEngine{
		enabled:       true,
		defaultAction: strings.ToLower(strings.TrimSpace(cfg.DefaultAction)),
		globalOps:     compileHeaderOps(cfg.RemoveHeaders, cfg.SetHeaders, cfg.ReplaceHeaders),
	}
	if engine.defaultAction == "" {
		engine.defaultAction = "allow"
	}
	for i, rule := range cfg.Rules {
		cr := compiledHeaderRule{
			name:    rule.Name,
			action:  strings.ToLower(strings.TrimSpace(rule.Action)),
			status:  rule.Status,
			message: rule.Message,
			ops:     compileHeaderOps(rule.RemoveHeaders, rule.SetHeaders, rule.ReplaceHeaders),
		}
		if cr.name == "" {
			cr.name = fmt.Sprintf("rule[%d]", i)
		}
		if cr.action == "" {
			cr.action = "allow"
		}
		if cr.status == 0 {
			cr.status = http.StatusForbidden
		}
		if rule.Agent != "" {
			if fn, err := compileAgentGlob(rule.Agent); err == nil {
				cr.agentMatch = fn
			}
		}
		if rule.MinVersion != "" {
			if v, ok := parseAgentVersion(rule.MinVersion); ok {
				cr.minVersion, cr.hasMin = v, true
			}
		}
		if rule.MaxVersion != "" {
			if v, ok := parseAgentVersion(rule.MaxVersion); ok {
				cr.maxVersion, cr.hasMax = v, true
			}
		}
		engine.rules = append(engine.rules, cr)
	}
	return engine
}

func compileHeaderOps(remove []string, set map[string]string, replace []config.HeaderReplaceConfig) headerOps {
	var ops headerOps
	for _, name := range remove {
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "" {
			ops = append(ops, headerOp{kind: headerOpRemove, header: name})
		}
	}
	if len(set) > 0 {
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			value := set[name]
			name = strings.TrimSpace(name)
			if name != "" {
				ops = append(ops, headerOp{kind: headerOpSet, header: name, value: value})
			}
		}
	}
	for _, rep := range replace {
		re, err := regexp.Compile(rep.Pattern)
		if err != nil {
			continue
		}
		ops = append(ops, headerOp{
			kind:        headerOpReplace,
			header:      strings.TrimSpace(rep.Header),
			pattern:     re,
			replacement: rep.Replacement,
		})
	}
	return ops
}

func compileAgentGlob(pattern string) (func(string) bool, error) {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if pattern == "" {
		return nil, fmt.Errorf("empty agent pattern")
	}
	expr := "^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$"
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	return func(s string) bool { return re.MatchString(strings.ToLower(strings.TrimSpace(s))) }, nil
}

// parseAgentVersion extracts numeric version components. Both "2.1.0" and
// "v2.1.0-beta" parse to [2,1,0]; non-numeric trailing tags are ignored.
func parseAgentVersion(v string) ([]int, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return nil, false
	}
	for i, r := range v {
		if (r < '0' || r > '9') && r != '.' {
			v = v[:i]
			break
		}
	}
	v = strings.Trim(v, ".")
	if v == "" {
		return nil, false
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func compareVersions(a, b []int) int {
	n := len(a)
	if len(b) > n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		var av, bv int
		if i < len(a) {
			av = a[i]
		}
		if i < len(b) {
			bv = b[i]
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	return 0
}

// detectAgentIdentity extracts an agent type and version from explicit headers
// or the User-Agent product token. Explicit X-Agent-Type/X-Agent-Version always
// win.
func detectAgentIdentity(h http.Header) (agentType, agentVersion string) {
	agentType = strings.TrimSpace(h.Get("X-Agent-Type"))
	agentVersion = strings.TrimSpace(h.Get("X-Agent-Version"))

	if agentType == "" || agentVersion == "" {
		if ua := strings.TrimSpace(h.Get("User-Agent")); ua != "" {
			first := ua
			if idx := strings.IndexAny(first, " \t"); idx >= 0 {
				first = first[:idx]
			}
			if slash := strings.Index(first, "/"); slash > 0 {
				if agentType == "" {
					agentType = strings.TrimSpace(first[:slash])
				}
				if agentVersion == "" {
					agentVersion = strings.TrimSpace(first[slash+1:])
				}
			} else if agentType == "" {
				agentType = strings.TrimSpace(first)
			}
		}
	}
	if agentType == "" {
		for _, name := range []string{"Originator", "X-Client-Name", "X-App"} {
			if v := strings.TrimSpace(h.Get(name)); v != "" {
				agentType = v
				break
			}
		}
	}
	if agentVersion == "" {
		for _, name := range []string{"X-Client-Version", "X-App-Version"} {
			if v := strings.TrimSpace(h.Get(name)); v != "" {
				agentVersion = v
				break
			}
		}
	}
	return agentType, agentVersion
}

func (e *headerPolicyEngine) evaluate(h http.Header) headerPolicyDecision {
	agentType, agentVersion := detectAgentIdentity(h)
	decision := headerPolicyDecision{
		Allowed:      true,
		AgentType:    agentType,
		AgentVersion: agentVersion,
	}
	if e == nil || !e.enabled {
		return decision
	}
	parsedVersion, hasParsedVersion := parseAgentVersion(agentVersion)
	for _, rule := range e.rules {
		if rule.agentMatch != nil && !rule.agentMatch(agentType) {
			continue
		}
		if rule.hasMin || rule.hasMax {
			if !hasParsedVersion {
				continue
			}
			if rule.hasMin && compareVersions(parsedVersion, rule.minVersion) < 0 {
				continue
			}
			if rule.hasMax && compareVersions(parsedVersion, rule.maxVersion) > 0 {
				continue
			}
		}
		if rule.action == "deny" {
			msg := rule.message
			if msg == "" {
				msg = fmt.Sprintf("agent %s/%s is blocked by header policy", agentType, agentVersion)
				if agentType == "" {
					msg = "agent is blocked by header policy"
				}
			}
			decision.Allowed = false
			decision.Status = rule.status
			if decision.Status == 0 {
				decision.Status = http.StatusForbidden
			}
			decision.Message = msg
			return decision
		}
		decision.ops = append(headerOps(nil), e.globalOps...)
		decision.ops = append(decision.ops, rule.ops...)
		return decision
	}
	if e.defaultAction == "deny" {
		decision.Allowed = false
		decision.Status = http.StatusForbidden
		decision.Message = "agent is blocked by header policy"
		return decision
	}
	decision.ops = append(headerOps(nil), e.globalOps...)
	return decision
}

func (ops headerOps) apply(h http.Header) {
	if len(ops) == 0 || h == nil {
		return
	}
	for _, op := range ops {
		switch op.kind {
		case headerOpRemove:
			for key := range h {
				if globMatchHeader(op.header, key) {
					delete(h, key)
				}
			}
		case headerOpSet:
			h.Set(op.header, op.value)
		case headerOpReplace:
			for key, values := range h {
				if !strings.EqualFold(key, op.header) {
					continue
				}
				replaced := make([]string, len(values))
				for i, v := range values {
					replaced[i] = op.pattern.ReplaceAllString(v, op.replacement)
				}
				h[key] = replaced
			}
		}
	}
}

// cacheFingerprint returns a deterministic representation of the applied
// header operations so response cache keys change when policy effects change.
func (ops headerOps) cacheFingerprint() string {
	if len(ops) == 0 {
		return ""
	}
	var b strings.Builder
	for _, op := range ops {
		b.WriteString(strconv.Itoa(int(op.kind)))
		b.WriteByte('\x1f')
		b.WriteString(strings.ToLower(op.header))
		b.WriteByte('\x1f')
		b.WriteString(op.value)
		b.WriteByte('\x1f')
		if op.pattern != nil {
			b.WriteString(op.pattern.String())
		}
		b.WriteByte('\x1f')
		b.WriteString(op.replacement)
		b.WriteByte('\n')
	}
	return b.String()
}

func globMatchHeader(pattern, name string) bool {
	pattern = strings.ToLower(pattern)
	name = strings.ToLower(name)
	if pattern == name {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return false
	}
	parts := strings.Split(pattern, "*")
	pos := 0
	for i, part := range parts {
		if part == "" {
			continue
		}
		idx := strings.Index(name[pos:], part)
		if idx < 0 {
			return false
		}
		if i == 0 && idx != 0 {
			return false
		}
		pos += idx + len(part)
	}
	if last := parts[len(parts)-1]; last != "" && !strings.HasSuffix(name, last) {
		return false
	}
	return true
}

// applyHeaderPolicy evaluates the configured policy for a request, records the
// detected agent on info, and returns a denial response when blocked.
func applyHeaderPolicy(c *gin.Context, info *RelayInfo) bool {
	if info == nil {
		return true
	}
	var engine *headerPolicyEngine
	if rt := currentRuntime(); rt != nil {
		engine = rt.headerPolicy
	}
	var decision headerPolicyDecision
	if c != nil && c.Request != nil {
		decision = engine.evaluate(c.Request.Header)
	} else {
		decision = engine.evaluate(http.Header{})
	}
	info.AgentType = decision.AgentType
	info.AgentVersion = decision.AgentVersion
	info.headerOps = decision.ops
	if decision.Allowed {
		return true
	}
	status := decision.Status
	if status == 0 {
		status = http.StatusForbidden
	}
	if c != nil {
		if info.RequestID != "" {
			c.Header("X-Request-ID", info.RequestID)
		}
		c.JSON(status, gin.H{"error": gin.H{
			"message": decision.Message,
			"type":    "header_policy_error",
			"code":    "agent_blocked",
		}})
		if !info.AuditWritten {
			logRelayResponse(info, nil, status, time.Since(info.StartTime), fmt.Errorf("%s", decision.Message))
		}
	}
	return false
}

// finalizeUpstreamHeaders applies request tracing and the configured header
// policy to an upstream request after adaptor/channel headers are set.
func finalizeUpstreamHeaders(req *http.Request, info *RelayInfo) {
	if req == nil || info == nil {
		return
	}
	if info.RequestID != "" {
		req.Header.Set("X-Request-ID", info.RequestID)
	}
	if len(info.headerOps) > 0 {
		info.headerOps.apply(req.Header)
	}
}
