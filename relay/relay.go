package relay

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/proxy"
	"github.com/llm-proxy/relay/constant"
	"github.com/llm-proxy/service"
)

var globalCfg *config.Config

func SetConfig(cfg *config.Config) {
	globalCfg = cfg
}

// generateRequestID creates a random hex ID for request tracing
func generateRequestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}

// getRequestTimeout returns the configured upstream request timeout.
// Returns 0 (no timeout) if not configured or set to "0".
func getRequestTimeout() time.Duration {
	if globalCfg == nil || globalCfg.Server.Timeout == "" {
		return 0
	}
	d, err := time.ParseDuration(globalCfg.Server.Timeout)
	if err != nil {
		return 0
	}
	return d
}

func RelayHandler(c *gin.Context) {
	startTime := time.Now()
	requestID := generateRequestID()

	path := c.Request.URL.Path
	mode := constant.Path2RelayMode(path)
	info := &RelayInfo{
		Mode:      mode,
		IsStream:  c.GetHeader("Accept") == "text/event-stream" || c.GetHeader("Accept") == "text/event-stream, */*",
		RequestID: requestID,
		StartTime: startTime,
	}

	body, _ := io.ReadAll(c.Request.Body)

	// DEBUG: log client request headers
	debugBody := string(body)
	if len(debugBody) > 1000 {
		debugBody = debugBody[:1000] + "..."
	}
	debugLog("[CLIENT REQUEST] path=%s, method=%s, body=%s", path, c.Request.Method, debugBody)
	for k, vv := range c.Request.Header {
		if k == "Authorization" || k == "X-Api-Key" || k == "x-api-key" {
			debugLog("[CLIENT REQUEST] header %s=[REDACTED]", k)
		} else {
			debugLog("[CLIENT REQUEST] header %s=%s", k, strings.Join(vv, ", "))
		}
	}

	var bodyMap map[string]any
	if json.Unmarshal(body, &bodyMap) == nil {
		if s, ok := bodyMap["stream"].(bool); ok && s {
			info.IsStream = true
		}
	}

	// Gemini streaming is indicated by endpoint name or alt=sse query param
	if strings.Contains(path, ":streamGenerateContent") {
		info.IsStream = true
	}
	if c.Query("alt") == "sse" {
		info.IsStream = true
	}

	clientAPIKey := c.GetHeader("X-API-Key")
	if clientAPIKey == "" {
		clientAPIKey = c.GetHeader("x-api-key")
	}
	if clientAPIKey == "" {
		clientAPIKey = strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
	}
	// Gemini API uses x-goog-api-key header
	if clientAPIKey == "" {
		clientAPIKey = c.GetHeader("X-Goog-Api-Key")
	}
	if clientAPIKey == "" {
		clientAPIKey = c.GetHeader("x-goog-api-key")
	}
	info.ClientAPIKey = clientAPIKey

	var bodyModel string
	if json.Unmarshal(body, &bodyMap) == nil {
		if m, ok := bodyMap["model"].(string); ok {
			bodyModel = m
		}
	}

	// For Gemini CLI, extract model from URL path (/v1beta/models/{model}:generateContent)
	if strings.Contains(path, "/models/") && (strings.Contains(path, ":generateContent") || strings.Contains(path, ":streamGenerateContent")) {
		if idx := strings.Index(path, "/models/"); idx >= 0 {
			remaining := path[idx+len("/models/"):]
			if colonIdx := strings.Index(remaining, ":"); colonIdx >= 0 {
				if bodyModel == "" {
					bodyModel = remaining[:colonIdx]
				}
			}
		}
	}

	// Determine initial channel and format
	ch, akConfig, fmt_ := resolveChannel(path, bodyModel, c, clientAPIKey)
	if ch == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no channel configured"})
		return
	}
	info.Format = fmt_

	// Resolve API key config and model-based routing
	resolvedCh, akCfg, akName := channel.ResolveAPIKey(clientAPIKey, bodyModel)
	if resolvedCh != nil {
		ch = resolvedCh
	}
	if akCfg != nil {
		akConfig = akCfg
		info.ClientAPIKeyName = akName
	}

	// Validate API key - if an API key was provided, it must be recognized
	if clientAPIKey != "" && !channel.IsKeyRecognized(clientAPIKey) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid API key"})
		return
	}

	if akConfig != nil && bodyModel != "" {
		if err := channel.CheckAPIKeyModelPermission(akConfig, bodyModel); err != nil {
			c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
			return
		}
	}

	// Build ordered channel list for retry
	var retryChannels []*config.ChannelConfig
	if globalCfg.Retry.Enabled {
		retryChannels = channel.GetOrderedChannels(true)
		// Deduplicate - remove already tried channel, keep order
		seen := make(map[string]bool)
		seen[ch.Name] = true
		filtered := make([]*config.ChannelConfig, 0, len(retryChannels))
		for _, rc := range retryChannels {
			if !seen[rc.Name] {
				filtered = append(filtered, rc)
				seen[rc.Name] = true
			}
		}
		retryChannels = append([]*config.ChannelConfig{ch}, filtered...)
	} else {
		retryChannels = []*config.ChannelConfig{ch}
	}

	maxAttempts := globalCfg.Retry.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	if maxAttempts > len(retryChannels) {
		maxAttempts = len(retryChannels)
	}

	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			logger.Request(info.RequestID).Warn("retry attempt",
				logger.Fields{"attempt": attempt + 1, "max_attempts": maxAttempts, "channel": retryChannels[attempt].Name})
		}

		// Check circuit breaker
		cb := getChannelCircuitBreaker(retryChannels[attempt].Name)
		if cb != nil && !cb.Allow() {
			logger.Request(info.RequestID).Warn("circuit breaker open",
				logger.Fields{"channel": retryChannels[attempt].Name, "code": logger.CodeCBOpen})
			lastErr = fmt.Errorf("circuit breaker open for channel %s", retryChannels[attempt].Name)
			continue
		}

		var err error
		if info.Format == "responses" {
			err = handleResponsesAutoDetect(c, path, mode, info, body, retryChannels[attempt], bodyModel, startTime)
		} else if info.Format == "responses_compact" {
			err = handleCompactAutoDetect(c, info, body, retryChannels[attempt], bodyModel)
		} else {
			err = sendAndHandleRequestWithAdaptor(c, path, mode, info, body, retryChannels[attempt], nil, bodyModel, startTime)
		}

		// Record circuit breaker result
		if cb != nil {
			if err != nil {
				cb.RecordFailure()
			} else {
				cb.RecordSuccess()
			}
		}

		if err == nil {
			return
		}

		// Check if retry is configured and should continue
		if !globalCfg.Retry.Enabled || attempt >= maxAttempts-1 {
			lastErr = err
			break
		}
		lastErr = err
	}

	// All attempts failed
	c.JSON(http.StatusBadGateway, gin.H{"error": "all channels failed: " + lastErr.Error()})
}

// handleResponsesAutoDetect tries passthrough first, falls back to protocol conversion.
func handleResponsesAutoDetect(c *gin.Context, path string, mode int, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string, startTime time.Time) error {
	// Parse model from body for cache lookup
	model := bodyModel
	if model == "" {
		var m struct{ Model string `json:"model"` }
		if json.Unmarshal(body, &m) == nil && m.Model != "" {
			model = m.Model
		}
	}
	upstreamModel := channel.ResolveModelAlias(model)

	// Check passthrough mode
	if ch.Passthrough == "always" {
		debugLog("[RESPONSES DETECT] passthrough=always for %s:%s", ch.Name, upstreamModel)
		return doResponsesPassthrough(c, info, body, ch, model)
	}
	if ch.Passthrough == "never" {
		debugLog("[RESPONSES DETECT] passthrough=never for %s:%s", ch.Name, upstreamModel)
		return sendAndHandleRequestWithAdaptor(c, path, mode, info, body, ch, nil, model, startTime)
	}

	// Check cache
	supported, known := supportsResponses(ch.Name, upstreamModel)
	if known {
		if supported {
			debugLog("[RESPONSES DETECT] cache hit: passthrough for %s:%s", ch.Name, upstreamModel)
			return doResponsesPassthrough(c, info, body, ch, model)
		}
		debugLog("[RESPONSES DETECT] cache hit: convert for %s:%s", ch.Name, upstreamModel)
		return sendAndHandleRequestWithAdaptor(c, path, mode, info, body, ch, nil, model, startTime)
	}

	// Unknown: try passthrough first
	debugLog("[RESPONSES DETECT] trying passthrough for %s:%s", ch.Name, upstreamModel)
	err := doResponsesPassthrough(c, info, body, ch, model)
	if err == nil {
		markResponsesSupport(ch.Name, upstreamModel, true)
		logger.Request(info.RequestID).Info("model supports native Responses API",
			logger.Fields{"model": upstreamModel, "channel": ch.Name})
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
	if ch.Format == "claude" {
		return sendAndHandleRequestWithAdaptor(c, path, mode, info, body, ch, &ResponsesToClaudeAdaptor{}, model, startTime)
	}
	return sendAndHandleRequestWithAdaptor(c, path, mode, info, body, ch, nil, model, startTime)
}

// doResponsesPassthrough sends a Responses request directly to upstream without conversion.
func doResponsesPassthrough(c *gin.Context, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string) error {
	adaptor := &ResponsesPassthroughAdaptor{}
	info.APIKey = ch.APIKey
	info.BaseURL = ch.BaseURL
	info.ChannelName = ch.Name
	info.CustomHeaders = ch.Headers
	info.Format = "responses"

	convertedReq, err := adaptor.ConvertRequest(c, info, body)
	if err != nil {
		return err
	}

	reqJSON, _ := json.Marshal(convertedReq)
	if len(globalCfg.ParamOverride) > 0 {
		reqBody := make(map[string]any)
		if json.Unmarshal(reqJSON, &reqBody) == nil {
			reqBody = ApplyParamOverride(reqBody, globalCfg.ParamOverride)
			reqJSON, _ = json.Marshal(reqBody)
		}
	}

	debugUpstreamBody := string(reqJSON)
	if len(debugUpstreamBody) > 1000 {
		debugUpstreamBody = debugUpstreamBody[:1000] + "..."
	}
	upstreamURL, _ := adaptor.GetRequestURL(info)
	debugLog("[PASSTHROUGH REQUEST] url=%s, body=%s", upstreamURL, debugUpstreamBody)

	reader := bytes.NewReader(reqJSON)
	resp, err := adaptor.DoRequest(c, info, reader)
	if err != nil {
		return err
	}
	httpResp := resp.(*http.Response)
	info.LastUpstreamStatusCode = httpResp.StatusCode

	// Check if upstream returned an error indicating Responses not supported
	if isResponsesUnsupportedError(httpResp.StatusCode) {
		bodyBytes, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		debugLog("[PASSTHROUGH] upstream returned %d, falling back: %s", httpResp.StatusCode, truncateStr(string(bodyBytes), 200))
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	// Other HTTP errors — pass through to client
	if httpResp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		info.LastUpstreamStatusCode = httpResp.StatusCode
		c.JSON(httpResp.StatusCode, map[string]any{"error": map[string]any{"message": string(bodyBytes), "type": "upstream_error"}})
		return nil
	}

	// Success — forward response to client
	if info.IsStream {
		if streamErr := adaptor.streamPassthrough(c, httpResp, info); streamErr != nil {
			return streamErr
		}
		channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
		return nil
	}

	bodyBytes, err := io.ReadAll(httpResp.Body)
	httpResp.Body.Close()
	if err != nil {
		return err
	}
	var result any
	if json.Unmarshal(bodyBytes, &result) == nil {
		if r, ok := result.(map[string]any); ok {
			if usage, ok := r["usage"].(map[string]any); ok {
				if v, ok := usage["input_tokens"].(float64); ok {
					info.InputTokens = int(v)
				} else if v, ok := usage["input_tokens"].(int); ok {
					info.InputTokens = v
				}
				if v, ok := usage["output_tokens"].(float64); ok {
					info.OutputTokens = int(v)
				} else if v, ok := usage["output_tokens"].(int); ok {
					info.OutputTokens = v
				}
			}
		}
		channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
		c.JSON(httpResp.StatusCode, result)
		return nil
	}
	// Fallback: return raw body
	c.Data(httpResp.StatusCode, "application/json", bodyBytes)
	return nil
}

// handleCompactAutoDetect tries passthrough first for /responses/compact, falls back to conversion.
func handleCompactAutoDetect(c *gin.Context, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string) error {
	model := bodyModel
	if model == "" {
		var m struct{ Model string `json:"model"` }
		if json.Unmarshal(body, &m) == nil && m.Model != "" {
			model = m.Model
		}
	}
	upstreamModel := channel.ResolveModelAlias(model)

	// Check passthrough mode
	if ch.Passthrough == "always" {
		debugLog("[COMPACT DETECT] passthrough=always for %s:%s", ch.Name, upstreamModel)
		return doCompactPassthrough(c, info, body, ch, model)
	}
	if ch.Passthrough == "never" {
		debugLog("[COMPACT DETECT] passthrough=never for %s:%s", ch.Name, upstreamModel)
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

	// Passthrough failed — check if it's a "not supported" or upstream routing error
	// For compact, we're more aggressive with fallback since it's a newer endpoint
	// and upstream support varies. Any HTTP error (not just 400/404/405) should trigger conversion.
	if info.LastUpstreamStatusCode >= 400 {
		markCompactSupport(ch.Name, upstreamModel, false)
		logger.Request(info.RequestID).Info("model does not support compact endpoint, using conversion",
			logger.Fields{"model": upstreamModel, "channel": ch.Name, "status": info.LastUpstreamStatusCode})
		return doCompactConversion(c, info, body, ch, model)
	}

	// Non-HTTP errors (network, timeout, etc.) — don't cache, just return
	return err
}

// doCompactPassthrough sends a compact request directly to upstream without conversion.
// Returns a non-nil error for any HTTP error so the caller can decide whether to fall back.
func doCompactPassthrough(c *gin.Context, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string) error {
	adaptor := &ResponsesCompactAdaptor{}
	info.APIKey = ch.APIKey
	info.BaseURL = ch.BaseURL
	info.ChannelName = ch.Name
	info.CustomHeaders = ch.Headers
	info.Format = "responses_compact"

	convertedReq, err := adaptor.ConvertRequest(c, info, body)
	if err != nil {
		return err
	}

	reqJSON, _ := json.Marshal(convertedReq)
	if len(globalCfg.ParamOverride) > 0 {
		reqBody := make(map[string]any)
		if json.Unmarshal(reqJSON, &reqBody) == nil {
			reqBody = ApplyParamOverride(reqBody, globalCfg.ParamOverride)
			reqJSON, _ = json.Marshal(reqBody)
		}
	}

	debugUpstreamBody := string(reqJSON)
	if len(debugUpstreamBody) > 1000 {
		debugUpstreamBody = debugUpstreamBody[:1000] + "..."
	}
	upstreamURL, _ := adaptor.GetRequestURL(info)
	debugLog("[COMPACT REQUEST] url=%s, body=%s", upstreamURL, debugUpstreamBody)

	reader := bytes.NewReader(reqJSON)
	resp, err := adaptor.DoRequest(c, info, reader)
	if err != nil {
		return err
	}
	httpResp := resp.(*http.Response)
	info.LastUpstreamStatusCode = httpResp.StatusCode

	// Any HTTP error — return error so caller can fall back to conversion
	if httpResp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		debugLog("[COMPACT] upstream returned %d: %s", httpResp.StatusCode, truncateStr(string(bodyBytes), 200))
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	// Success — forward response to client
	result, err := adaptor.DoResponse(c, httpResp, info)
	if err != nil {
		return err
	}
	channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
	c.JSON(http.StatusOK, result)
	return nil
}

// doCompactConversion converts a compact request to Chat Completions format, sends it upstream,
// and converts the response back to compact format.
func doCompactConversion(c *gin.Context, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string) error {
	// Parse compact request
	var compactReq dto.OpenAIResponsesCompactRequest
	if err := json.Unmarshal(body, &compactReq); err != nil {
		return fmt.Errorf("failed to parse compact request: %w", err)
	}

	info.OriginModel = compactReq.Model
	info.UpstreamModel = channel.ResolveModelAlias(compactReq.Model)
	info.APIKey = ch.APIKey
	info.BaseURL = ch.BaseURL
	info.ChannelName = ch.Name
	info.CustomHeaders = ch.Headers

	// Convert compact → chat
	chatReq, err := CompactRequestToChatRequest(&compactReq)
	if err != nil {
		return fmt.Errorf("failed to convert compact to chat: %w", err)
	}
	chatReq.Model = info.UpstreamModel

	reqJSON, _ := json.Marshal(chatReq)

	// Apply param override
	if len(globalCfg.ParamOverride) > 0 {
		reqBody := make(map[string]any)
		if json.Unmarshal(reqJSON, &reqBody) == nil {
			reqBody = ApplyParamOverride(reqBody, globalCfg.ParamOverride)
			reqJSON, _ = json.Marshal(reqBody)
		}
	}

	debugBody := string(reqJSON)
	if len(debugBody) > 1000 {
		debugBody = debugBody[:1000] + "..."
	}
	debugLog("[COMPACT CONVERT] url=%s/v1/chat/completions, body=%s", ch.BaseURL, debugBody)

	// Build URL
	upstreamURL := ch.BaseURL
	if strings.HasSuffix(upstreamURL, "/v1") {
		upstreamURL += "/chat/completions"
	} else {
		upstreamURL += "/v1/chat/completions"
	}

	// Send request
	httpReq, err := http.NewRequest("POST", upstreamURL, bytes.NewReader(reqJSON))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+ch.APIKey)
	for k, v := range ch.Headers {
		httpReq.Header.Set(k, v)
	}

	client := proxy.GetClientWithTimeout(getRequestTimeout())
	httpResp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer httpResp.Body.Close()
	info.LastUpstreamStatusCode = httpResp.StatusCode

	// Check for retry trigger
	if shouldRetry(httpResp) {
		respBody, _ := io.ReadAll(httpResp.Body)
		logger.Request(info.RequestID).Warn("compact retry trigger",
			logger.Fields{"status": httpResp.StatusCode, "code": logger.CodeRelayRetryExhausted, "body": truncateStr(string(respBody), 200)})
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	respBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return err
	}

	if httpResp.StatusCode != http.StatusOK {
		c.JSON(httpResp.StatusCode, map[string]any{"error": map[string]any{"message": string(respBody), "type": "upstream_error"}})
		return nil
	}

	// Parse chat response
	var chatResp map[string]any
	if err := json.Unmarshal(respBody, &chatResp); err != nil {
		c.Data(httpResp.StatusCode, "application/json", respBody)
		return nil
	}

	// Convert chat → compact response
	compactResp, err := ChatResponseToCompactResponse(chatResp, info.OriginModel)
	if err != nil {
		return fmt.Errorf("failed to convert chat to compact: %w", err)
	}

	// Extract usage
	if compactResp.Usage != nil {
		info.InputTokens = compactResp.Usage.InputTokens
		info.OutputTokens = compactResp.Usage.OutputTokens
	}

	channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
	c.JSON(http.StatusOK, compactResp)
	return nil
}

func resolveChannel(path string, bodyModel string, c *gin.Context, clientAPIKey string) (*config.ChannelConfig, *config.APIKeyConfig, string) {
	format := ""

	if strings.HasSuffix(path, "/messages") && !strings.Contains(path, "/v1/chat/") {
		ch := channel.GetDefault()
		format = "claude"
		return ch, nil, format
	} else if strings.Contains(path, "/models/") && (strings.Contains(path, ":generateContent") || strings.Contains(path, ":streamGenerateContent")) {
		// Extract model from Gemini path: /v1beta/models/{model}:generateContent
		if idx := strings.Index(path, "/models/"); idx >= 0 {
			remaining := path[idx+len("/models/"):]
			if colonIdx := strings.Index(remaining, ":"); colonIdx >= 0 {
				pathModel := remaining[:colonIdx]
				if bodyModel == "" {
					bodyModel = pathModel
				}
			}
		}
		ch := channel.GetDefault()
		format = "gemini_to_openai"
		return ch, nil, format
	} else if strings.HasPrefix(path, "/v1/responses/compact") {
		ch := channel.GetDefault()
		format = "responses_compact"
		return ch, nil, format
	} else if strings.HasPrefix(path, "/v1/responses") {
		ch := channel.GetDefault()
		format = "responses"
		return ch, nil, format
	} else {
		targetFormat := c.GetHeader("X-Target-Format")
		channelName := c.GetHeader("X-Channel")
		var ch *config.ChannelConfig
		if channelName != "" {
			ch = channel.GetByName(channelName)
		} else if targetFormat != "" {
			ch = channel.GetByFormat(targetFormat)
		} else {
			ch = channel.GetByAPIKey(clientAPIKey)
			if ch == nil {
				ch = channel.GetDefault()
			}
		}
		return ch, nil, format
	}
}

func sendAndHandleRequest(c *gin.Context, path string, mode int, info *RelayInfo, body []byte, ch *config.ChannelConfig, bodyModel string, startTime time.Time) error {
	return sendAndHandleRequestWithAdaptor(c, path, mode, info, body, ch, nil, bodyModel, startTime)
}

func sendAndHandleRequestWithAdaptor(c *gin.Context, path string, mode int, info *RelayInfo, body []byte, ch *config.ChannelConfig, adaptorOverride Adaptor, bodyModel string, startTime time.Time) error {
	// Setup channel info
	info.APIKey = ch.APIKey
	info.BaseURL = ch.BaseURL
	info.ChannelName = ch.Name
	info.CustomHeaders = ch.Headers
	if ch.Format != "" {
		info.Format = ch.Format
	}

	// Parse thinking/reasoning model suffix
	baseModel, thinkingLevel := parseModelThinkingSuffix(bodyModel)
	if thinkingLevel != "" {
		info.ThinkingLevel = thinkingLevel
	}
	// Use the base model for the request
	if baseModel != bodyModel {
		bodyModel = baseModel
	}

	// DEBUG: log routing decisions
	debugLog("[ROUTING] channel=%s, format=%s, model=%s, is_stream=%v, origin_model=%s, upstream_model=%s, thinking=%s",
		info.ChannelName, info.Format, bodyModel, info.IsStream, info.OriginModel, info.UpstreamModel, info.ThinkingLevel)

	// Set OriginModel from bodyModel if not already set (needed for Gemini URL path model)
	if info.OriginModel == "" {
		info.OriginModel = bodyModel
	}

	adaptor := adaptorOverride
	if adaptor == nil {
		adaptor = GetAdaptorByFormat(info.Format, mode)
	}

	convertedReq, err := adaptor.ConvertRequest(c, info, body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return err
	}

	// Pre-count input tokens using tiktoken
	if openaiReq, ok := convertedReq.(*dto.OpenAIChatRequest); ok {
		info.PreCountTokens = service.CountRequestTokens(openaiReq)
	}

	reqJSON, _ := json.Marshal(convertedReq)

	// Apply parameter override
	if len(globalCfg.ParamOverride) > 0 {
		reqBody := make(map[string]any)
		if json.Unmarshal(reqJSON, &reqBody) == nil {
			reqBody = ApplyParamOverride(reqBody, globalCfg.ParamOverride)
			reqJSON, _ = json.Marshal(reqBody)
		}
	}

	// DEBUG: log converted request (truncated to 1000 bytes)
	debugUpstreamBody := string(reqJSON)
	if len(debugUpstreamBody) > 1000 {
		debugUpstreamBody = debugUpstreamBody[:1000] + "..."
	}
	upstreamURL, _ := adaptor.GetRequestURL(info)
	debugLog("[UPSTREAM REQUEST] url=%s, body=%s", upstreamURL, debugUpstreamBody)
	reader := bytes.NewReader(reqJSON)

	resp, err := adaptor.DoRequest(c, info, reader)
	if err != nil {
		return err
	}

	httpResp := resp.(*http.Response)

	// Check if this response should trigger a retry
	if shouldRetry(httpResp) {
		body, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		logger.Request(info.RequestID).Warn("relay retry trigger",
			logger.Fields{"status": httpResp.StatusCode, "code": logger.CodeRelayRetryExhausted, "body": truncateStr(string(body), 200)})
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	// Check for upstream HTTP errors before entering streaming paths.
	// Without this, streaming handlers silently produce empty responses on 4xx/5xx.
	if httpResp.StatusCode >= 400 {
		bodyBytes, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		errMsg := truncateStr(string(bodyBytes), 500)
		logger.Request(info.RequestID).Error("upstream error",
			logger.Fields{"status": httpResp.StatusCode, "code": logger.CodeRelayUpstreamError, "error": errMsg})
		c.JSON(httpResp.StatusCode, map[string]any{"error": map[string]any{"message": errMsg, "type": "upstream_error"}})
		return nil
	}

	if info.IsStream && info.Format == "claude" {
		if streamErr := adaptor.(*ClaudeToOpenAIAdaptor).streamClaudeResponse(c, httpResp, info); streamErr != nil {
			logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), streamErr)
			return streamErr
		}
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
		channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
		return nil
	}

	if info.IsStream && (info.Format == "gemini" || info.Format == "gemini_to_openai") {
		if streamErr := adaptor.(*GeminiToOpenAIAdaptor).streamGeminiResponse(c, httpResp, info); streamErr != nil {
			logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), streamErr)
			return streamErr
		}
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
		channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
		return nil
	}

	if info.IsStream && info.Format == "openai_to_gemini" {
		if streamErr := adaptor.(*OpenAIToGeminiAdaptor).streamGeminiToOpenAI(c, httpResp, info); streamErr != nil {
			logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), streamErr)
			return streamErr
		}
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
		channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
		return nil
	}

	if info.IsStream && info.Format == "responses" {
		if streamErr := adaptor.(*ResponsesAdaptor).streamChatToResponses(c, httpResp, info); streamErr != nil {
			logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), streamErr)
			return streamErr
		}
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
		channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
		return nil
	}

	if info.IsStream && info.Format == "responses_to_claude" {
		if streamErr := adaptor.(*ResponsesToClaudeAdaptor).streamClaudeToResponses(c, httpResp, info); streamErr != nil {
			logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), streamErr)
			return streamErr
		}
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
		channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
		return nil
	}

	result, err := adaptor.DoResponse(c, httpResp, info)
	if err != nil {
		return err
	}

	if info.IsStream {
		c.Header("Content-Type", "text/event-stream")
		c.Header("Cache-Control", "no-cache")
		c.Header("Connection", "keep-alive")
		if s, ok := result.(string); ok {
			_, _ = c.Writer.WriteString(s)
		}
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
		channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
		return nil
	}

	if r, ok := result.(map[string]any); ok {
		if usage, ok := r["usage"].(map[string]any); ok {
			for _, field := range []string{"prompt_tokens", "input_tokens"} {
				if v, ok := usage[field]; ok {
					switch t := v.(type) {
					case float64:
						info.InputTokens = int(t)
					case int:
						info.InputTokens = t
					}
				}
			}
			for _, field := range []string{"completion_tokens", "output_tokens"} {
				if v, ok := usage[field]; ok {
					switch t := v.(type) {
					case float64:
						info.OutputTokens = int(t)
					case int:
						info.OutputTokens = t
					}
				}
			}
		}
	}

	// Fallback to pre-counted tokens if upstream didn't return usage
	if info.InputTokens == 0 {
		info.InputTokens = info.PreCountTokens
	}

	logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
	channel.RecordStats(info.ClientAPIKeyName, info.OriginModel, info.InputTokens, info.OutputTokens)
	c.JSON(httpResp.StatusCode, result)
	return nil
}

// parseModelThinkingSuffix extracts thinking level from model name suffix.
// Model names ending with "-thinking" get reasoning set to "high".
// Model names ending with "-nothinking" get reasoning set to "none".
// Returns the base model name and the thinking level (empty string if no suffix).
func parseModelThinkingSuffix(model string) (string, string) {
	if model == "" {
		return model, ""
	}
	if strings.HasSuffix(model, "-thinking") {
		return strings.TrimSuffix(model, "-thinking"), "high"
	}
	if strings.HasSuffix(model, "-nothinking") {
		return strings.TrimSuffix(model, "-nothinking"), "none"
	}
	return model, ""
}

func shouldRetry(resp *http.Response) bool {
	if !globalCfg.Retry.Enabled {
		return false
	}

	statusCodes := globalCfg.Retry.StatusCodes
	if len(statusCodes) == 0 {
		statusCodes = []int{429, 500, 502, 503, 504}
	}

	for _, sc := range statusCodes {
		if resp.StatusCode == sc {
			return true
		}
	}
	return false
}
