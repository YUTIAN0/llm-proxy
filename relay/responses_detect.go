package relay

import (
	"sync"
	"time"
)

// negativeSupportTTL bounds how long a "not supported" probe result is cached,
// so transient upstream errors (e.g. 500) do not permanently disable native
// Responses/compact passthrough for a channel+model.
const negativeSupportTTL = 10 * time.Minute

type supportEntry struct {
	supported bool
	expires   time.Time
}

// modelResponsesSupport records whether a channel+model combination supports
// native Responses API (true = passthrough works, false = needs conversion).
// Key format: "channelName:modelName"
var modelResponsesSupport sync.Map

// supportsResponses checks if the given channel+model supports native Responses API.
// Returns (supported, known): if known is false, the model hasn't been tested yet
// or a negative result has expired.
func supportsResponses(channelName, model string) (supported, known bool) {
	key := channelName + ":" + model
	v, ok := modelResponsesSupport.Load(key)
	if !ok {
		return false, false
	}
	entry, ok := v.(supportEntry)
	if !ok {
		return false, false
	}
	if entry.expires.IsZero() || time.Now().Before(entry.expires) {
		return entry.supported, true
	}
	modelResponsesSupport.Delete(key)
	return false, false
}

// markResponsesSupport records whether a channel+model supports native Responses API.
func markResponsesSupport(channelName, model string, supported bool) {
	key := channelName + ":" + model
	entry := supportEntry{supported: supported}
	if !supported {
		entry.expires = time.Now().Add(negativeSupportTTL)
	}
	modelResponsesSupport.Store(key, entry)
}

// isResponsesUnsupportedError returns true if the HTTP status code indicates
// the upstream doesn't support the Responses API endpoint.
// Includes 500 because some upstreams (e.g. new-api/vllm) return 500 when
// they don't properly handle the Responses API format.
func isResponsesUnsupportedError(statusCode int) bool {
	return statusCode == 400 || statusCode == 404 || statusCode == 405 || statusCode == 500
}

// modelCompactSupport records whether a channel+model combination supports
// the /responses/compact endpoint (true = passthrough works, false = unsupported).
// Key format: "channelName:modelName"
var modelCompactSupport sync.Map

// supportsCompact checks if the given channel+model supports the compact endpoint.
func supportsCompact(channelName, model string) (supported, known bool) {
	key := channelName + ":" + model
	v, ok := modelCompactSupport.Load(key)
	if !ok {
		return false, false
	}
	entry, ok := v.(supportEntry)
	if !ok {
		return false, false
	}
	if entry.expires.IsZero() || time.Now().Before(entry.expires) {
		return entry.supported, true
	}
	modelCompactSupport.Delete(key)
	return false, false
}

// markCompactSupport records whether a channel+model supports the compact endpoint.
func markCompactSupport(channelName, model string, supported bool) {
	key := channelName + ":" + model
	entry := supportEntry{supported: supported}
	if !supported {
		entry.expires = time.Now().Add(negativeSupportTTL)
	}
	modelCompactSupport.Store(key, entry)
}
