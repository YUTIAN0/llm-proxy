package sensitive

import (
	"fmt"
	"strings"
	"sync"
)

// Vault stores reversible token mappings for a single request.
type Vault struct {
	mu          sync.Mutex
	maxTokens   int
	maxBytes    int
	nextIndex   map[EntityType]int
	tokenToOrig map[string]string
	origToToken map[string]string
	bytes       int
}

func newVault(maxTokens, maxBytes int) *Vault {
	return &Vault{
		maxTokens: maxTokens,
		maxBytes:  maxBytes,
	}
}

func tokenKey(entity EntityType, original string) string {
	return string(entity) + "\x00" + original
}

// TokenFor returns a stable placeholder token for the given entity/value,
// storing the original text in the vault when first seen.
func (v *Vault) TokenFor(entity EntityType, original string) (string, error) {
	if v == nil {
		return "", fmt.Errorf("vault is nil")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.origToToken == nil {
		v.nextIndex = make(map[EntityType]int)
		v.tokenToOrig = make(map[string]string)
		v.origToToken = make(map[string]string)
	}

	key := tokenKey(entity, original)
	if tok, ok := v.origToToken[key]; ok {
		return tok, nil
	}
	if v.maxTokens > 0 && len(v.tokenToOrig) >= v.maxTokens {
		return "", fmt.Errorf("%w: max_tokens=%d", ErrVaultLimit, v.maxTokens)
	}
	if v.maxBytes > 0 && v.bytes+len(original) > v.maxBytes {
		return "", fmt.Errorf("%w: max_bytes=%d", ErrVaultLimit, v.maxBytes)
	}
	idx := v.nextIndex[entity] + 1
	v.nextIndex[entity] = idx
	tok := fmt.Sprintf("[REDACTED_%s_%d]", entity, idx)
	v.tokenToOrig[tok] = original
	v.origToToken[key] = tok
	v.bytes += len(original)
	return tok, nil
}

// Lookup returns the original text for a token, if known.
func (v *Vault) Lookup(token string) (string, bool) {
	if v == nil {
		return "", false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	orig, ok := v.tokenToOrig[token]
	return orig, ok
}

// Len returns the number of stored tokens.
func (v *Vault) Len() int {
	if v == nil {
		return 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.tokenToOrig)
}

// restoreTokens replaces known placeholder tokens in s with their originals.
func (v *Vault) restoreTokens(s string) string {
	if v == nil || s == "" {
		return s
	}
	if !strings.Contains(s, "[REDACTED_") {
		return s
	}
	matches := restoreTokenRegexp.FindAllStringIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.tokenToOrig) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		tok := s[m[0]:m[1]]
		orig, ok := v.tokenToOrig[tok]
		if !ok {
			continue
		}
		if m[0] < last {
			continue
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(orig)
		last = m[1]
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}
