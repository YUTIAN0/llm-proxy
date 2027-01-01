package sensitive

import (
	"strings"
	"unicode/utf8"
)

const maxTokenCandidateLen = 192
const tokenPrefix = "[REDACTED_"

// TextPipeline performs stateful one-way response filtering and token
// restoration over a byte stream. It holds back a bounded tail so tokens and
// sensitive spans that straddle chunk boundaries are handled correctly.
type TextPipeline struct {
	eng      *Engine
	vault    *Vault
	session  *Session
	filter   bool
	restore  bool
	window   int
	pending  []byte
	jsonArgs bool
}

func newTextPipeline(eng *Engine, vault *Vault, session *Session, filter, restore bool, window int) *TextPipeline {
	if window < 1 {
		window = 1
	}
	return &TextPipeline{
		eng:     eng,
		vault:   vault,
		session: session,
		filter:  filter,
		restore: restore,
		window:  window,
	}
}

func (p *TextPipeline) Feed(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	if !p.filter && !p.restore {
		return append([]byte(nil), data...)
	}
	if p.jsonArgs {
		p.pending = append(p.pending, data...)
		return nil
	}
	p.pending = append(p.pending, data...)
	if !p.filter {
		cut := len(p.pending)
		if p.restore {
			if hold := tokenHoldStart(string(p.pending)); hold < cut {
				cut = hold
			}
		}
		if cut <= 0 {
			return nil
		}
		chunk := p.pending[:cut]
		out := p.processChunk(string(chunk))
		copy(p.pending, p.pending[cut:])
		p.pending = p.pending[:len(p.pending)-cut]
		return []byte(out)
	}

	if len(p.pending) <= p.window {
		return nil
	}
	text := string(p.pending)
	safeCut := len(p.pending) - p.window
	spans := p.eng.collectSpans(text)
	for _, sp := range spans {
		ctxStart := sp.ContextStart
		if ctxStart > sp.Start {
			ctxStart = sp.Start
		}
		if ctxStart < safeCut && sp.End > safeCut {
			safeCut = ctxStart
			break
		}
	}
	// Never split an existing placeholder/token or a start of an incomplete one.
	for _, m := range placeholderRegexp.FindAllStringIndex(text, -1) {
		if m[0] < safeCut && m[1] > safeCut {
			safeCut = m[0]
		}
	}
	if hold := tokenHoldStart(text); hold < safeCut {
		safeCut = hold
	}
	safeCut = utf8Boundary(text, safeCut)
	if safeCut <= 0 {
		return nil
	}
	prefix := text[:safeCut]
	prefixSpans := make([]Span, 0, len(spans))
	for _, sp := range spans {
		if sp.Start >= safeCut {
			break
		}
		if sp.End <= safeCut {
			prefixSpans = append(prefixSpans, sp)
		}
	}
	out := p.applyFilterAndRestore(prefix, prefixSpans)
	copy(p.pending, p.pending[safeCut:])
	p.pending = p.pending[:len(p.pending)-safeCut]
	return []byte(out)
}

func (p *TextPipeline) Flush() []byte {
	if len(p.pending) == 0 {
		return nil
	}
	if p.jsonArgs {
		data := p.pending
		p.pending = nil
		if p.session != nil && p.session.eng != nil {
			return p.session.processRawResponse(data)
		}
		text := string(data)
		if p.filter {
			spans := p.eng.collectSpans(text)
			return []byte(p.applyFilterAndRestore(text, spans))
		}
		if p.restore && p.vault != nil {
			return []byte(p.vault.restoreTokens(text))
		}
		return data
	}
	text := string(p.pending)
	p.pending = nil
	if !p.filter {
		return []byte(p.processChunk(text))
	}
	spans := p.eng.collectSpans(text)
	return []byte(p.applyFilterAndRestore(text, spans))
}

func (p *TextPipeline) processChunk(text string) string {
	if p.filter {
		return p.applyFilterAndRestore(text, p.eng.collectSpans(text))
	}
	if p.restore && p.vault != nil {
		return p.vault.restoreTokens(text)
	}
	return text
}

func (p *TextPipeline) applyFilterAndRestore(text string, spans []Span) string {
	out := text
	if p.filter && len(spans) > 0 {
		if filtered, _, err := applySpans(text, spans, nil, p.session, "response"); err == nil {
			out = filtered
		}
	}
	if p.restore && p.vault != nil {
		out = p.vault.restoreTokens(out)
	}
	return out
}

// tokenHoldStart returns the index from which an incomplete placeholder token
// at the tail of s starts. It returns len(s) when no tail needs holding.
func tokenHoldStart(s string) int {
	n := len(s)
	if n == 0 {
		return 0
	}
	start := n - maxTokenCandidateLen
	if start < 0 {
		start = 0
	}
	idx := strings.LastIndexByte(s[start:], '[')
	if idx < 0 {
		return n
	}
	idx += start
	candidate := s[idx:]
	if len(candidate) > maxTokenCandidateLen {
		return n
	}
	if strings.ContainsRune(candidate, ']') {
		return n
	}
	if strings.HasPrefix(tokenPrefix, candidate) || strings.HasPrefix(candidate, tokenPrefix) {
		if strings.HasPrefix(candidate, tokenPrefix) {
			rest := candidate[len(tokenPrefix):]
			for i := 0; i < len(rest); i++ {
				c := rest[i]
				if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
					return n
				}
			}
		}
		return idx
	}
	return n
}

func utf8Boundary(s string, cut int) int {
	if cut >= len(s) {
		return len(s)
	}
	if cut <= 0 {
		return 0
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return cut
}

// ProcessResponseText applies response filtering and token restoration to a
// complete string value (used for SSE snapshots and one-shot fields).
func (s *Session) ProcessResponseText(text string) string {
	if s == nil || s.eng == nil || text == "" {
		return text
	}
	out := text
	if s.FilterResponse {
		spans := s.eng.collectSpans(text)
		if len(spans) > 0 {
			if filtered, _, err := applySpans(text, spans, nil, s, "response"); err == nil {
				out = filtered
			}
		}
	}
	if s.RestoreResponse && s.Vault != nil {
		out = s.Vault.restoreTokens(out)
	}
	return out
}
