package relay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/proxy"
)

// handleResponsesAutoDetect tries passthrough first, falls back to protocol conversion.
func handleResponsesAutoDetect(c *gin.Context, path string, mode int, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string, startTime time.Time) error {
	// Parse model from body for cache lookup
	model := bodyModel
	if model == "" {
		var m struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(body, &m) == nil && m.Model != "" {
			model = m.Model
		}
	}
	upstreamModel := resolveUpstreamModel(info, model)

	// Check passthrough mode
	if ch.Passthrough == "always" {
		debugLog("[RESPONSES DETECT] passthrough=always for %s:%s", ch.Name, upstreamModel)
		return doResponsesPassthrough(c, info, body, ch, model)
	}
	if ch.Passthrough == "never" {
		debugLog("[RESPONSES DETECT] passthrough=never for %s:%s", ch.Name, upstreamModel)
		info.LastUpstreamStatusCode = 0
		info.RetryAfter = 0
		info.UpstreamErrorType = ""
		info.UpstreamErrorCode = ""
		return sendAndHandleRequestWithAdaptor(c, path, mode, info, body, ch, responsesConversionAdaptor(ch), model, startTime)
	}

	// Check cache
	supported, known := supportsResponses(ch.Name, upstreamModel)
	if known {
		if supported {
			debugLog("[RESPONSES DETECT] cache hit: passthrough for %s:%s", ch.Name, upstreamModel)
			return doResponsesPassthrough(c, info, body, ch, model)
		}
		debugLog("[RESPONSES DETECT] cache hit: convert for %s:%s", ch.Name, upstreamModel)
		return sendAndHandleRequestWithAdaptor(c, path, mode, info, body, ch, responsesConversionAdaptor(ch), model, startTime)
	}

	// Unknown: try passthrough first
	debugLog("[RESPONSES DETECT] trying passthrough for %s:%s", ch.Name, upstreamModel)
	err := doResponsesPassthrough(c, info, body, ch, model)
	if err == nil {
		// Only a successful response proves native support; auth/rate-limit/5xx
		// errors were already forwarded to the client and say nothing about it.
		if info.LastUpstreamStatusCode == http.StatusOK {
			markResponsesSupport(ch.Name, upstreamModel, true)
			logger.Request(info.RequestID).Info("model supports native Responses API",
				logger.Fields{"model": upstreamModel, "channel": ch.Name})
		}
		return nil
	}

	// Passthrough failed — check if it's a "not supported" error
	if !isResponsesUnsupportedError(info.LastUpstreamStatusCode) {
		// Other errors (network, timeout, etc.) — don't cache, just return
		return err
	}

	// Upstream doesn't support Responses — mark and fall back to conversion
	markResponsesSupport(ch.Name, upstreamModel, false)
	logger.Request(info.RequestID).Info("model does not support Responses API, using conversion",
		logger.Fields{"model": upstreamModel, "channel": ch.Name})
	info.LastUpstreamStatusCode = 0
	info.RetryAfter = 0
	info.UpstreamErrorType = ""
	info.UpstreamErrorCode = ""
	return sendAndHandleRequestWithAdaptor(c, path, mode, info, body, ch, responsesConversionAdaptor(ch), model, startTime)
}

// responsesConversionAdaptor returns a dedicated adaptor for Responses conversion
// when the upstream channel speaks a non-OpenAI format.
func responsesConversionAdaptor(ch *config.ChannelConfig) Adaptor {
	if ch != nil && ch.Format == "claude" {
		return &ResponsesToClaudeAdaptor{}
	}
	return nil
}

// doResponsesPassthrough sends a Responses request directly to upstream without conversion.
func doResponsesPassthrough(c *gin.Context, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string) (err error) {
	adaptor := &ResponsesPassthroughAdaptor{}
	applyChannelUpstreamInfo(info, ch)
	info.Format = "responses"
	info.UpstreamFormat = "responses"
	setOriginModel(info, bodyModel)
	info.UpstreamModel = resolveUpstreamModel(info, bodyModel)

	convertedReq, err := adaptor.ConvertRequest(c, info, body)
	if err != nil {
		return err
	}

	reqJSON, err := json.Marshal(convertedReq)
	if err != nil {
		return fmt.Errorf("failed to marshal upstream request: %w", err)
	}
	if rules := paramOverrideRules(); len(rules) > 0 {
		reqBody := make(map[string]any)
		if json.Unmarshal(reqJSON, &reqBody) == nil {
			reqBody = ApplyParamOverride(reqBody, rules)
			reqJSON, err = json.Marshal(reqBody)
			if err != nil {
				return fmt.Errorf("failed to marshal overridden request: %w", err)
			}
		}
	}

	upstreamURL, _ := adaptor.GetRequestURL(info)
	if isDebugEnabled() {
		debugLog("[PASSTHROUGH REQUEST] url=%s, body=%s", upstreamURL, debugBytesForLog(info, reqJSON, 1000))
	}

	reader := bytes.NewReader(reqJSON)
	resp, err := adaptor.DoRequest(c, info, reader)
	if err != nil {
		return err
	}
	httpResp := resp.(*http.Response)
	info.LastUpstreamStatusCode = httpResp.StatusCode
	wrapStreamIdleTimeout(httpResp, info)

	if shouldRotateUpstreamKey(info, ch, httpResp.StatusCode) {
		info.RetryAfter = parseRetryAfter(httpResp.Header.Get("Retry-After"), time.Now())
		bodyBytes, _ := io.ReadAll(io.LimitReader(httpResp.Body, 64<<10))
		httpResp.Body.Close()
		recordUpstreamErrorBody(info, bodyBytes)
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	// Check if upstream returned an error indicating Responses not supported
	if isResponsesUnsupportedError(httpResp.StatusCode) {
		bodyBytes, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		recordUpstreamErrorBody(info, bodyBytes)
		debugLog("[PASSTHROUGH] upstream returned %d, falling back: %s", httpResp.StatusCode, debugBytesForLog(info, bodyBytes, 200))
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	// Retryable failures should fail over to another channel instead of
	// immediately surfacing a transient upstream error.
	if shouldRetryStatus(httpResp.StatusCode) {
		info.RetryAfter = parseRetryAfter(httpResp.Header.Get("Retry-After"), time.Now())
		bodyBytes, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		recordUpstreamErrorBody(info, bodyBytes)
		debugLog("[PASSTHROUGH] retryable upstream status %d: %s", httpResp.StatusCode, debugBytesForLog(info, bodyBytes, 200))
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	// Other HTTP errors — pass through to client
	if httpResp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		info.LastUpstreamStatusCode = httpResp.StatusCode
		recordUpstreamErrorBody(info, bodyBytes)
		if info.moreFallbackModels {
			return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
		}
		if ra := httpResp.Header.Get("Retry-After"); ra != "" {
			c.Header("Retry-After", ra)
		}
		recordChannelStats(info, info.OriginModel)
		c.JSON(httpResp.StatusCode, map[string]any{"error": map[string]any{"message": string(bodyBytes), "type": "upstream_error"}})
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(info.StartTime), nil)
		return nil
	}

	// Success — forward response to client
	if info.IsStream {
		guard, restore := installFirstByteGuard(c)
		streamErr := adaptor.streamPassthrough(c, httpResp, info)
		restore()
		if streamErr == nil && guard != nil && !guard.wasCommitted() {
			streamErr = errEmptyUpstreamStream
		}
		if streamErr != nil {
			if info.UpstreamErrorType == "" {
				info.UpstreamErrorType = classifyStreamError(streamErr)
			}
			recordChannelStats(info, info.OriginModel)
			if c.Writer.Written() {
				logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(info.StartTime), streamErr)
			}
			return streamErr
		}
		recordChannelStats(info, info.OriginModel)
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(info.StartTime), nil)
		return nil
	}

	bodyBytes, err := io.ReadAll(httpResp.Body)
	httpResp.Body.Close()
	if err != nil {
		return err
	}
	contentType := httpResp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	var result any
	if json.Unmarshal(bodyBytes, &result) == nil {
		if r, ok := result.(map[string]any); ok {
			applyUsageFromResponseMap(&info.TokenUsage, r)
		}
		if responseCacheWritable(info) {
			if marshaled, marshalErr := json.Marshal(result); marshalErr == nil {
				storeResponseCache(c, info, httpResp.StatusCode, contentType, marshaled)
				recordChannelStats(info, info.OriginModel)
				c.Data(httpResp.StatusCode, "application/json; charset=utf-8", marshaled)
				logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(info.StartTime), nil)
				return nil
			}
		}
		recordChannelStats(info, info.OriginModel)
		c.JSON(httpResp.StatusCode, result)
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(info.StartTime), nil)
		return nil
	}
	// Fallback: return raw body
	storeResponseCache(c, info, httpResp.StatusCode, contentType, bodyBytes)
	recordChannelStats(info, info.OriginModel)
	c.Data(httpResp.StatusCode, contentType, bodyBytes)
	logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(info.StartTime), nil)
	return nil
}

// handleCompactAutoDetect tries passthrough first for /responses/compact, falls back to conversion.
func handleCompactAutoDetect(c *gin.Context, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string) error {
	model := bodyModel
	if model == "" {
		var m struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(body, &m) == nil && m.Model != "" {
			model = m.Model
		}
	}
	upstreamModel := resolveUpstreamModel(info, model)

	// Check passthrough mode
	if ch.Passthrough == "always" {
		debugLog("[COMPACT DETECT] passthrough=always for %s:%s", ch.Name, upstreamModel)
		return doCompactPassthrough(c, info, body, ch, model)
	}
	if ch.Passthrough == "never" {
		debugLog("[COMPACT DETECT] passthrough=never for %s:%s", ch.Name, upstreamModel)
		info.LastUpstreamStatusCode = 0
		info.RetryAfter = 0
		info.UpstreamErrorType = ""
		info.UpstreamErrorCode = ""
		return doCompactConversion(c, info, body, ch, model)
	}

	// Check cache
	supported, known := supportsCompact(ch.Name, upstreamModel)
	if known {
		if supported {
			debugLog("[COMPACT DETECT] cache hit: passthrough for %s:%s", ch.Name, upstreamModel)
			return doCompactPassthrough(c, info, body, ch, model)
		}
		debugLog("[COMPACT DETECT] cache hit: convert for %s:%s", ch.Name, upstreamModel)
		return doCompactConversion(c, info, body, ch, model)
	}

	// Unknown: try passthrough first
	debugLog("[COMPACT DETECT] trying passthrough for %s:%s", ch.Name, upstreamModel)
	err := doCompactPassthrough(c, info, body, ch, model)
	if err == nil {
		markCompactSupport(ch.Name, upstreamModel, true)
		logger.Request(info.RequestID).Info("model supports native compact endpoint",
			logger.Fields{"model": upstreamModel, "channel": ch.Name})
		return nil
	}

	// Pooled key failures must rotate keys on the same channel instead of
	// falling back to compact endpoint conversion.
	if shouldRotateUpstreamKey(info, ch, info.LastUpstreamStatusCode) {
		return err
	}

	// Passthrough failed — check if it's a "not supported" or upstream routing error
	// For compact, we're more aggressive with fallback since it's a newer endpoint
	// and upstream support varies. Any HTTP error (not just 400/404/405) should trigger conversion.
	if info.LastUpstreamStatusCode >= 400 {
		// Retry non-5xx retryable statuses (e.g. 429) on another channel, but
		// treat 5xx as a possible endpoint outage and fall back to conversion
		// instead of failing the request outright.
		if shouldRetryStatus(info.LastUpstreamStatusCode) &&
			info.LastUpstreamStatusCode < http.StatusInternalServerError &&
			!isResponsesUnsupportedError(info.LastUpstreamStatusCode) {
			return err
		}
		status := info.LastUpstreamStatusCode
		markCompactSupport(ch.Name, upstreamModel, false)
		logger.Request(info.RequestID).Info("model does not support compact endpoint, using conversion",
			logger.Fields{"model": upstreamModel, "channel": ch.Name, "status": status})
		info.LastUpstreamStatusCode = 0
		info.RetryAfter = 0
		info.UpstreamErrorType = ""
		info.UpstreamErrorCode = ""
		return doCompactConversion(c, info, body, ch, model)
	}

	// Non-HTTP errors (network, timeout, etc.) — don't cache, just return
	return err
}

// doCompactPassthrough sends a compact request directly to upstream without conversion.
// Returns a non-nil error for any HTTP error so the caller can decide whether to fall back.
func doCompactPassthrough(c *gin.Context, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string) (err error) {
	adaptor := &ResponsesCompactAdaptor{}
	applyChannelUpstreamInfo(info, ch)
	info.Format = "responses_compact"
	info.UpstreamFormat = "responses_compact"
	setOriginModel(info, bodyModel)
	info.UpstreamModel = resolveUpstreamModel(info, bodyModel)

	convertedReq, err := adaptor.ConvertRequest(c, info, body)
	if err != nil {
		return err
	}

	reqJSON, err := json.Marshal(convertedReq)
	if err != nil {
		return fmt.Errorf("failed to marshal upstream request: %w", err)
	}
	if rules := paramOverrideRules(); len(rules) > 0 {
		reqBody := make(map[string]any)
		if json.Unmarshal(reqJSON, &reqBody) == nil {
			reqBody = ApplyParamOverride(reqBody, rules)
			reqJSON, err = json.Marshal(reqBody)
			if err != nil {
				return fmt.Errorf("failed to marshal overridden request: %w", err)
			}
		}
	}

	upstreamURL, _ := adaptor.GetRequestURL(info)
	if isDebugEnabled() {
		debugLog("[COMPACT REQUEST] url=%s, body=%s", upstreamURL, debugBytesForLog(info, reqJSON, 1000))
	}

	reader := bytes.NewReader(reqJSON)
	resp, err := adaptor.DoRequest(c, info, reader)
	if err != nil {
		return err
	}
	httpResp := resp.(*http.Response)
	info.LastUpstreamStatusCode = httpResp.StatusCode
	wrapStreamIdleTimeout(httpResp, info)

	// Any HTTP error — return error so caller can fall back to conversion
	if httpResp.StatusCode != http.StatusOK {
		info.RetryAfter = parseRetryAfter(httpResp.Header.Get("Retry-After"), time.Now())
		bodyBytes, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		recordUpstreamErrorBody(info, bodyBytes)
		debugLog("[COMPACT] upstream returned %d: %s", httpResp.StatusCode, debugBytesForLog(info, bodyBytes, 200))
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	// Success — forward response to client
	result, err := adaptor.DoResponse(c, httpResp, info)
	if err != nil {
		return err
	}
	if responseCacheWritable(info) {
		if cacheBody, err := json.Marshal(result); err == nil {
			storeResponseCache(c, info, http.StatusOK, "application/json", cacheBody)
			recordChannelStats(info, info.OriginModel)
			c.Data(http.StatusOK, "application/json; charset=utf-8", cacheBody)
			logRelayResponse(info, adaptor, info.LastUpstreamStatusCode, time.Since(info.StartTime), nil)
			return nil
		}
	}
	recordChannelStats(info, info.OriginModel)
	c.JSON(http.StatusOK, result)
	logRelayResponse(info, adaptor, info.LastUpstreamStatusCode, time.Since(info.StartTime), nil)
	return nil
}

// doCompactConversion converts a compact request to Chat Completions format, sends it upstream,
// and converts the response back to compact format.
func doCompactConversion(c *gin.Context, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string) (err error) {
	// Parse compact request
	var compactReq dto.OpenAIResponsesCompactRequest
	if err := json.Unmarshal(body, &compactReq); err != nil {
		return fmt.Errorf("failed to parse compact request: %w", err)
	}

	setOriginModel(info, compactReq.Model)
	info.UpstreamModel = resolveUpstreamModel(info, compactReq.Model)
	applyChannelUpstreamInfo(info, ch)
	info.UpstreamFormat = "openai"

	// Convert compact → chat
	chatReq, err := CompactRequestToChatRequest(&compactReq)
	if err != nil {
		return fmt.Errorf("failed to convert compact to chat: %w", err)
	}
	chatReq.Model = info.UpstreamModel

	reqJSON, err := json.Marshal(chatReq)
	if err != nil {
		return fmt.Errorf("failed to marshal upstream request: %w", err)
	}

	// Apply param override
	if rules := paramOverrideRules(); len(rules) > 0 {
		reqBody := make(map[string]any)
		if json.Unmarshal(reqJSON, &reqBody) == nil {
			reqBody = ApplyParamOverride(reqBody, rules)
			reqJSON, err = json.Marshal(reqBody)
			if err != nil {
				return fmt.Errorf("failed to marshal overridden request: %w", err)
			}
		}
	}

	if isDebugEnabled() {
		debugLog("[COMPACT CONVERT] url=%s/v1/chat/completions, body=%s", ch.BaseURL, debugBytesForLog(info, reqJSON, 1000))
	}

	// Build URL
	upstreamURL := ch.BaseURL
	if strings.HasSuffix(upstreamURL, "/v1") {
		upstreamURL += "/chat/completions"
	} else {
		upstreamURL += "/v1/chat/completions"
	}

	// Send request
	httpReq, err := newUpstreamRequest(c, info, "POST", upstreamURL, bytes.NewReader(reqJSON))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+info.APIKey)
	for k, v := range ch.Headers {
		httpReq.Header.Set(k, v)
	}
	finalizeUpstreamHeaders(httpReq, info)

	client := proxy.GetClientWithTimeout(getRequestTimeout())
	httpResp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer httpResp.Body.Close()
	info.LastUpstreamStatusCode = httpResp.StatusCode
	wrapStreamIdleTimeout(httpResp, info)

	if shouldRotateUpstreamKey(info, ch, httpResp.StatusCode) {
		info.RetryAfter = parseRetryAfter(httpResp.Header.Get("Retry-After"), time.Now())
		respBody, _ := io.ReadAll(io.LimitReader(httpResp.Body, 64<<10))
		recordUpstreamErrorBody(info, respBody)
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	// Check for retry trigger
	if shouldRetry(httpResp) {
		info.RetryAfter = parseRetryAfter(httpResp.Header.Get("Retry-After"), time.Now())
		respBody, _ := io.ReadAll(httpResp.Body)
		recordUpstreamErrorBody(info, respBody)
		logger.Request(info.RequestID).Warn("compact retry trigger",
			logger.Fields{"status": httpResp.StatusCode, "code": logger.CodeRelayRetryExhausted, "body": truncateStr(info.redactLog(string(respBody)), 200)})
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	respBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return err
	}

	if httpResp.StatusCode != http.StatusOK {
		recordUpstreamErrorBody(info, respBody)
		if info.moreFallbackModels {
			return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
		}
		if ra := httpResp.Header.Get("Retry-After"); ra != "" {
			c.Header("Retry-After", ra)
		}
		recordChannelStats(info, info.OriginModel)
		c.JSON(httpResp.StatusCode, map[string]any{"error": map[string]any{"message": string(respBody), "type": "upstream_error"}})
		logRelayResponse(info, &ResponsesCompactAdaptor{}, httpResp.StatusCode, time.Since(info.StartTime), nil)
		return nil
	}

	// Parse chat response
	var chatResp map[string]any
	if err := json.Unmarshal(respBody, &chatResp); err != nil {
		recordChannelStats(info, info.OriginModel)
		c.Data(httpResp.StatusCode, "application/json", respBody)
		logRelayResponse(info, &ResponsesCompactAdaptor{}, httpResp.StatusCode, time.Since(info.StartTime), nil)
		return nil
	}

	// Convert chat → compact response
	compactResp, err := ChatResponseToCompactResponse(chatResp, info.OriginModel)
	if err != nil {
		return fmt.Errorf("failed to convert chat to compact: %w", err)
	}

	// Extract usage
	applyResponsesUsage(&info.TokenUsage, compactResp.Usage)

	if responseCacheWritable(info) {
		if cacheBody, err := json.Marshal(compactResp); err == nil {
			storeResponseCache(c, info, http.StatusOK, "application/json", cacheBody)
			recordChannelStats(info, info.OriginModel)
			c.Data(http.StatusOK, "application/json; charset=utf-8", cacheBody)
			logRelayResponse(info, &ResponsesCompactAdaptor{}, http.StatusOK, time.Since(info.StartTime), nil)
			return nil
		}
	}
	recordChannelStats(info, info.OriginModel)
	c.JSON(http.StatusOK, compactResp)
	logRelayResponse(info, &ResponsesCompactAdaptor{}, http.StatusOK, time.Since(info.StartTime), nil)
	return nil
}
