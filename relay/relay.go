package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/metrics"
	"github.com/llm-proxy/relay/constant"
	"github.com/llm-proxy/service"
)

var configPtr atomic.Pointer[config.Config]

type relayRuntime struct {
	cfg         *config.Config
	timeout     time.Duration
	retryPolicy retryPolicy
	promptCache config.PromptCacheResolved
	auditFile   string
}

var runtimeConfigPtr atomic.Pointer[relayRuntime]

// SetConfig atomically replaces the active configuration. Safe to call from
// the hot-reload loop while requests are in flight.
func SetConfig(cfg *config.Config) {
	configPtr.Store(cfg)
	sensitiveEnginePtr.Store(compileSensitiveEngine(cfg))
	runtimeConfigPtr.Store(buildRelayRuntime(cfg))
	configureResponseCache(cfg)
}

func buildRelayRuntime(cfg *config.Config) *relayRuntime {
	if cfg == nil {
		return &relayRuntime{promptCache: (config.PromptCacheConfig{}).Resolved()}
	}
	rt := &relayRuntime{
		cfg:         cfg,
		retryPolicy: retryPolicyFromConfig(cfg),
		promptCache: cfg.PromptCache.Resolved(),
		auditFile:   cfg.Log.AuditFile,
	}
	if cfg.Server.Timeout != "" {
		if d, err := time.ParseDuration(cfg.Server.Timeout); err == nil {
			rt.timeout = d
		}
	}
	return rt
}

func currentRuntime() *relayRuntime {
	return runtimeConfigPtr.Load()
}

func currentConfig() *config.Config {
	return configPtr.Load()
}

// currentConfigSnapshot returns config and retry policy from the same runtime
// snapshot so requests never combine fields from two different reloads.
func currentConfigSnapshot() (*config.Config, retryPolicy) {
	if rt := currentRuntime(); rt != nil {
		cfg := rt.cfg
		if cfg == nil {
			cfg = currentConfig()
		}
		return cfg, rt.retryPolicy
	}
	cfg := currentConfig()
	return cfg, retryPolicyFromConfig(cfg)
}

func currentAuditFile() string {
	if rt := currentRuntime(); rt != nil {
		return rt.auditFile
	}
	if cfg := currentConfig(); cfg != nil {
		return cfg.Log.AuditFile
	}
	return ""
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
	if rt := currentRuntime(); rt != nil {
		return rt.timeout
	}
	cfg := currentConfig()
	if cfg == nil || cfg.Server.Timeout == "" {
		return 0
	}
	d, err := time.ParseDuration(cfg.Server.Timeout)
	if err != nil {
		return 0
	}
	return d
}

func RelayHandler(c *gin.Context) {
	startTime := time.Now()
	path := c.Request.URL.Path
	mode := constant.Path2RelayMode(path)
	if isNonChatPassthroughMode(mode) {
		RelayPassthroughHandler(c)
		return
	}

	cfg, policy := currentConfigSnapshot()
	if cfg == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "relay not configured"})
		return
	}

	metrics.IncInFlight()
	defer metrics.DecInFlight()

	requestID := generateRequestID()
	info := &RelayInfo{
		Mode:      mode,
		Endpoint:  path,
		Method:    c.Request.Method,
		ClientIP:  c.ClientIP(),
		UserAgent: c.Request.UserAgent(),
		IsStream:  c.GetHeader("Accept") == "text/event-stream" || c.GetHeader("Accept") == "text/event-stream, */*",
		RequestID: requestID,
		StartTime: startTime,
	}
	var akConfig *config.APIKeyConfig
	endpoint := endpointLabel(path)
	defer func() {
		if info.FirstTokenRecorded && !info.FirstTokenTime.IsZero() {
			info.FirstTokenLatency = info.FirstTokenTime.Sub(startTime)
			metrics.ObserveFirstToken(info.FirstTokenLatency)
		}
		metrics.ObserveRequest(endpoint, c.Writer.Status(), time.Since(startTime))
		if info.InputTokens > 0 || info.OutputTokens > 0 || info.CacheReadTokens > 0 || info.CacheCreationTokens > 0 || info.ReasoningTokens > 0 ||
			info.InputAudioTokens > 0 || info.InputImageTokens > 0 || info.InputTextTokens > 0 || info.OutputAudioTokens > 0 || info.OutputTextTokens > 0 ||
			info.AcceptedPredictionTokens > 0 || info.RejectedPredictionTokens > 0 || info.ToolUsePromptTokens > 0 ||
			len(info.CacheTokensDetails) > 0 || len(info.ThoughtsTokensDetails) > 0 {
			metrics.AddTokenUsage(info.ChannelName, info.OriginModel, info.InputTokens, info.OutputTokens,
				info.CacheReadTokens, info.CacheCreationTokens, info.ReasoningTokens,
				TokenDetailsFromUsage(&info.TokenUsage))
		}
		if akConfig != nil {
			channel.RecordAPIKeyUsage(akConfig.Key, channel.UsageStats{
				InputTokens:         info.InputTokens,
				OutputTokens:        info.OutputTokens,
				CacheReadTokens:     info.CacheReadTokens,
				CacheCreationTokens: info.CacheCreationTokens,
				ReasoningTokens:     info.ReasoningTokens,
			})
		}
	}()

	const maxBodyBytes = 64 << 20 // 64 MiB
	if c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBodyBytes)
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large or unreadable"})
		return
	}

	body, err = prepareSensitiveRequest(info, body)
	if err != nil {
		writeSensitiveLimitError(c, err)
		return
	}

	// DEBUG: log client request headers
	if isDebugEnabled() {
		debugBody := debugBytesForLog(info, body, 1000)
		debugLog("[CLIENT REQUEST] path=%s, method=%s, body=%s", path, c.Request.Method, debugBody)
		for k, vv := range c.Request.Header {
			switch strings.ToLower(k) {
			case "authorization", "proxy-authorization", "x-api-key", "x-goog-api-key", "cookie", "set-cookie":
				debugLog("[CLIENT REQUEST] header %s=[REDACTED]", k)
			default:
				debugLog("[CLIENT REQUEST] header %s=%s", k, debugStringForLog(info, strings.Join(vv, ", "), 0))
			}
		}
	}

	var bodyProbe struct {
		Model  json.RawMessage `json:"model"`
		Stream json.RawMessage `json:"stream"`
	}
	var bodyModel string
	if json.Unmarshal(body, &bodyProbe) == nil {
		var stream bool
		if json.Unmarshal(bodyProbe.Stream, &stream) == nil && stream {
			info.IsStream = true
		}
		var model string
		if json.Unmarshal(bodyProbe.Model, &model) == nil {
			bodyModel = model
		}
	}

	// Gemini streaming is indicated by endpoint name or alt=sse query param
	if strings.Contains(path, ":streamGenerateContent") {
		info.IsStream = true
	}
	if c.Query("alt") == "sse" {
		info.IsStream = true
	}

	restoreSensitiveWriter := installSensitiveResponseWriter(c, info)
	defer restoreSensitiveWriter()

	clientAPIKey := extractClientAPIKey(c)
	info.ClientAPIKey = clientAPIKey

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

	// Strip -thinking / -nothinking suffix before routing and conversion so that
	// alias resolution, channel selection and upstream requests use the base model.
	if baseModel, thinkingLevel := parseModelThinkingSuffix(bodyModel); thinkingLevel != "" {
		info.ThinkingLevel = thinkingLevel
		bodyModel = baseModel
		var bodyMap map[string]any
		if json.Unmarshal(body, &bodyMap) == nil && bodyMap != nil {
			bodyMap["model"] = baseModel
			if b, err := json.Marshal(bodyMap); err == nil {
				body = b
			}
		}
	}

	// Determine the client format from the path.
	pathFormat, defaultCh := resolvePathFormat(path)
	info.Format = pathFormat

	// Validate API key - if an API key was provided, it must be recognized.
	if clientAPIKey != "" && !channel.IsKeyRecognized(clientAPIKey) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid API key"})
		return
	}
	if cfg.RequireValidKey && (clientAPIKey == "" || !channel.IsKeyRecognized(clientAPIKey)) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "API key required"})
		return
	}

	// Resolve API key config and model-based routing candidates.
	resolvedCandidates, akCfg, akName := channel.ResolveChannelCandidates(clientAPIKey, bodyModel)
	akConfig = akCfg
	if akName != "" {
		info.ClientAPIKeyName = akName
	}
	if akConfig != nil && bodyModel != "" {
		if err := channel.CheckAPIKeyModelPermission(akConfig, bodyModel); err != nil {
			c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
			return
		}
	}

	// Explicit routing headers take precedence: X-Channel > X-Target-Format.
	explicitChannel := false
	var explicitCh *config.ChannelConfig
	if name := c.GetHeader("X-Channel"); name != "" {
		if found := channel.GetByName(name); found != nil {
			explicitCh = found
			explicitChannel = true
		}
	}
	if explicitCh == nil {
		if targetFormat := c.GetHeader("X-Target-Format"); targetFormat != "" {
			if found := channel.GetByFormat(targetFormat); found != nil {
				explicitCh = found
				explicitChannel = true
			}
		}
	}

	var candidates []*config.ChannelConfig
	if explicitCh != nil {
		candidates = []*config.ChannelConfig{explicitCh}
		if cfg.Retry.Enabled {
			fallback := resolvedCandidates
			if len(fallback) == 0 {
				fallback = channel.GetOrderedChannels(true)
			}
			orderedFallback := channel.OrderChannels(fallback, bodyModel, cfg.Routing.Strategy)
			for _, rc := range orderedFallback {
				if rc.Name != explicitCh.Name {
					candidates = append(candidates, rc)
				}
			}
		}
	} else {
		candidates = resolvedCandidates
		if len(candidates) == 0 && defaultCh != nil {
			candidates = []*config.ChannelConfig{defaultCh}
		}
		if len(candidates) > 0 {
			candidates = channel.OrderChannels(candidates, bodyModel, cfg.Routing.Strategy)
		}
	}
	// Preserve failover to remaining configured channels after model-scoped
	// candidates have been considered.
	if cfg.Retry.Enabled && len(candidates) > 0 {
		seen := make(map[string]bool, len(candidates))
		for _, ch := range candidates {
			seen[ch.Name] = true
		}
		var extras []*config.ChannelConfig
		for _, ch := range channel.GetOrderedChannels(true) {
			if !seen[ch.Name] {
				extras = append(extras, ch)
			}
		}
		candidates = append(candidates, channel.OrderChannels(extras, bodyModel, cfg.Routing.Strategy)...)
	}
	_ = explicitChannel
	if len(candidates) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no channel configured"})
		return
	}

	// API key rate limits and token quotas (RPM/TPM/daily/monthly).
	if akConfig != nil {
		if err := channel.CheckAPIKeyLimits(clientAPIKey, akConfig); err != nil {
			var rlErr *channel.RateLimitError
			if errors.As(err, &rlErr) {
				metrics.RecordRateLimit(rlErr.Scope)
				if rlErr.RetryAfter > 0 {
					c.Header("Retry-After", strconv.Itoa(int(math.Ceil(rlErr.RetryAfter.Seconds()))))
				}
			} else {
				metrics.RecordRateLimit("api_key")
			}
			c.JSON(http.StatusTooManyRequests, gin.H{"error": gin.H{
				"message": err.Error(),
				"type":    "rate_limit_error",
				"code":    "rate_limit_exceeded",
			}})
			return
		}
	}

	// Non-retry mode only tries the single best candidate.
	if !cfg.Retry.Enabled {
		candidates = candidates[:1]
	}
	if bodyModel != "" {
		if info.OriginModel == "" {
			info.OriginModel = bodyModel
		}
		if info.UpstreamModel == "" {
			info.UpstreamModel = channel.ResolveModelAlias(bodyModel)
		}
	}
	prepareResponseCache(c, info, cfg, body, bodyModel)
	if lookupResponseCache(c, info) {
		return
	}
	maxAttempts := cfg.Retry.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	if maxAttempts > len(candidates) {
		maxAttempts = len(candidates)
	}

	var lastErr error
	allBusy := true
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if isContextCanceled(c) {
			return
		}
		ch := candidates[attempt]
		// Reset per-attempt state so a previous failed attempt (e.g. a 404
		// from passthrough probing) cannot leak into auto-detect decisions or
		// accounting for the next channel.
		info.LastUpstreamStatusCode = 0
		resetTokenUsage(&info.TokenUsage)
		info.ResetPreCount()
		info.FirstTokenTime = time.Time{}
		info.FirstTokenRecorded = false
		info.FirstTokenLatency = 0
		info.RetryAfter = 0
		info.UpstreamErrorType = ""
		info.UpstreamErrorCode = ""
		info.AttemptStartTime = time.Time{}
		info.AuditWritten = false

		if attempt > 0 {
			logger.Request(info.RequestID).Warn("retry attempt",
				logger.Fields{"attempt": attempt + 1, "max_attempts": maxAttempts, "channel": ch.Name})
		}

		// Circuit breaker is scoped to channel+model so one model's failures
		// do not unnecessarily disable other models on the same channel.
		cb := getModelCircuitBreaker(ch.Name, bodyModel)
		if cb != nil {
			allowed := cb.Allow()
			metrics.SetCircuitBreakerState(ch.Name, bodyModel, cb.State())
			if !allowed {
				logger.Request(info.RequestID).Warn("circuit breaker open",
					logger.Fields{"channel": ch.Name, "model": bodyModel, "code": logger.CodeCBOpen})
				lastErr = fmt.Errorf("circuit breaker open for channel %s", ch.Name)
				continue
			}
		}

		if !channel.TryAcquireChannel(ch.Name) {
			logger.Request(info.RequestID).Warn("channel concurrency limit reached",
				logger.Fields{"channel": ch.Name, "code": logger.CodeChannelUnavailable})
			lastErr = fmt.Errorf("channel %s at max concurrency", ch.Name)
			metrics.RecordRateLimit("channel_concurrency")
			continue
		}
		allBusy = false

		attemptStart := time.Now()
		if attempt == 0 {
			info.QueueDuration += attemptStart.Sub(startTime)
		}
		info.AttemptStartTime = attemptStart
		info.AttemptedChannels = append(info.AttemptedChannels, ch.Name)
		var err error
		if info.Format == "responses" {
			err = handleResponsesAutoDetect(c, path, mode, info, body, ch, bodyModel, startTime)
		} else if info.Format == "responses_compact" {
			err = handleCompactAutoDetect(c, info, body, ch, bodyModel)
		} else {
			err = sendAndHandleRequestWithAdaptor(c, path, mode, info, body, ch, nil, bodyModel, startTime)
		}
		channel.ReleaseChannel(ch.Name)

		attemptDur := time.Since(attemptStart)
		info.UpstreamDuration += attemptDur
		info.AttemptStartTime = time.Time{}
		metrics.ObserveUpstream(ch.Name, bodyModel, info.LastUpstreamStatusCode, attemptDur)
		if err != nil && info.UpstreamErrorType == "" {
			if info.LastUpstreamStatusCode == 0 {
				info.UpstreamErrorType = classifyRelayError(err)
			} else {
				info.UpstreamErrorType = "upstream_error"
			}
		}
		// Record circuit breaker result. Upstream 5xx and transport errors
		// count as failures; 4xx client errors do not trip the breaker.
		if cb != nil {
			if err != nil || info.LastUpstreamStatusCode >= 500 {
				cb.RecordFailure()
			} else {
				cb.RecordSuccess()
			}
			metrics.SetCircuitBreakerState(ch.Name, bodyModel, cb.State())
		}

		if err == nil {
			return
		}

		// Never retry once a response has been (partially) written to the client.
		if c.Writer.Written() {
			lastErr = err
			break
		}
		if isContextCanceled(c) {
			return
		}

		// Check if retry is configured and should continue.
		if !cfg.Retry.Enabled || attempt >= maxAttempts-1 {
			lastErr = err
			break
		}
		delay := policy.delay(attempt, info.RetryAfter)
		info.RetryCount++
		metrics.RecordRetry(ch.Name, retryReason(err, info.LastUpstreamStatusCode))
		logger.Request(info.RequestID).Warn("retry scheduled",
			logger.Fields{"attempt": attempt + 1, "delay_ms": delay.Milliseconds(), "channel": ch.Name, "status": info.LastUpstreamStatusCode})
		if delay > 0 {
			waitStart := time.Now()
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
				info.QueueDuration += time.Since(waitStart)
			case <-c.Request.Context().Done():
				timer.Stop()
				return
			}
		}
		lastErr = err
	}

	if isContextCanceled(c) {
		return
	}
	// All attempts failed. If a handler already wrote an error or partial
	// stream response, do not append a second JSON body on top of it.
	if lastErr == nil {
		lastErr = fmt.Errorf("all channels failed")
	}
	if !c.Writer.Written() {
		status := http.StatusBadGateway
		if allBusy {
			status = http.StatusServiceUnavailable
		}
		if !info.AuditWritten {
			logRelayResponse(info, nil, status, time.Since(startTime), lastErr)
		}
		c.JSON(status, gin.H{"error": "all channels failed: " + lastErr.Error()})
	}
}

func retryReason(err error, status int) string {
	if status > 0 {
		return strconv.Itoa(status)
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "network"
}

// EndpointLabel maps a request path to its normalized metrics/audit endpoint label.
func EndpointLabel(path string) string { return endpointLabel(path) }

func endpointLabel(path string) string {
	switch {
	case strings.HasPrefix(path, "/v1/responses/compact"):
		return "/v1/responses/compact"
	case strings.HasPrefix(path, "/v1/responses"):
		return "/v1/responses"
	case strings.HasSuffix(path, "/messages"):
		return "/v1/messages"
	case strings.Contains(path, ":streamGenerateContent"), strings.Contains(path, ":generateContent"):
		return "/v1beta/generateContent"
	case strings.HasPrefix(path, "/v1/chat/completions"):
		return "/v1/chat/completions"
	default:
		return path
	}
}

func sendAndHandleRequestWithAdaptor(c *gin.Context, path string, mode int, info *RelayInfo, body []byte, ch *config.ChannelConfig, adaptorOverride Adaptor, bodyModel string, startTime time.Time) error {
	// Setup channel info
	info.APIKey = ch.APIKey
	info.BaseURL = ch.BaseURL
	info.ChannelName = ch.Name
	info.CustomHeaders = ch.Headers

	// DEBUG: log routing decisions
	debugLog("[ROUTING] channel=%s, format=%s, model=%s, is_stream=%v, origin_model=%s, upstream_model=%s, thinking=%s",
		info.ChannelName, info.Format, bodyModel, info.IsStream, info.OriginModel, info.UpstreamModel, info.ThinkingLevel)

	// Set OriginModel from bodyModel if not already set (needed for Gemini URL path model)
	if info.OriginModel == "" {
		info.OriginModel = bodyModel
	}

	adaptor := adaptorOverride
	if adaptor == nil {
		adaptor = selectAdaptor(info.Format, ch.Format, mode)
	}
	info.UpstreamFormat = upstreamFormatForAdaptor(adaptor)

	convertedReq, err := adaptor.ConvertRequest(c, info, body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return err
	}

	// Defer tiktoken pre-counting until upstream usage is known to be missing.
	switch req := convertedReq.(type) {
	case *dto.OpenAIChatRequest:
		info.SetPreCountProvider(func() int { return service.CountRequestTokens(req) })
	case map[string]any:
		info.SetPreCountProvider(func() int { return service.CountRequestMapTokens(req) })
	default:
		info.ResetPreCount()
	}

	reqJSON, err := json.Marshal(convertedReq)
	if err != nil {
		return fmt.Errorf("failed to marshal upstream request: %w", err)
	}

	// Inject upstream prompt-cache hints for Claude Messages requests.
	if info.UpstreamFormat == "claude" {
		if pc := currentPromptCacheConfig(); pc.Enabled {
			if updated, injected, cacheErr := applyPromptCacheToJSON(reqJSON, pc); cacheErr == nil {
				reqJSON = updated
				info.PromptCacheInjected += injected
			} else {
				debugLog("[PROMPT CACHE] injection failed: %v", cacheErr)
			}
		}
	}

	// Apply parameter override
	if reqCfg := currentConfig(); reqCfg != nil && len(reqCfg.ParamOverride) > 0 {
		reqBody := make(map[string]any)
		if json.Unmarshal(reqJSON, &reqBody) == nil {
			reqBody = ApplyParamOverride(reqBody, reqCfg.ParamOverride)
			reqJSON, err = json.Marshal(reqBody)
			if err != nil {
				return fmt.Errorf("failed to marshal overridden request: %w", err)
			}
		}
	}
	if info.UpstreamFormat == "claude" {
		info.PromptCacheExtendedTTL = bytes.Contains(reqJSON, []byte(`"ttl":"1h"`))
	}

	upstreamURL, _ := adaptor.GetRequestURL(info)
	if isDebugEnabled() {
		debugUpstreamBody := debugBytesForLog(info, reqJSON, 1000)
		debugLog("[UPSTREAM REQUEST] url=%s, body=%s", upstreamURL, debugUpstreamBody)
	}
	reader := bytes.NewReader(reqJSON)

	resp, err := adaptor.DoRequest(c, info, reader)
	if err != nil {
		return err
	}

	httpResp := resp.(*http.Response)
	info.LastUpstreamStatusCode = httpResp.StatusCode

	// Check if this response should trigger a retry
	if shouldRetry(httpResp) {
		info.RetryAfter = parseRetryAfter(httpResp.Header.Get("Retry-After"), time.Now())
		body, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		recordUpstreamErrorBody(info, body)
		logger.Request(info.RequestID).Warn("relay retry trigger",
			logger.Fields{"status": httpResp.StatusCode, "code": logger.CodeRelayRetryExhausted, "body": truncateStr(info.redactLog(string(body)), 200)})
		return fmt.Errorf("upstream returned %d", httpResp.StatusCode)
	}

	// Check for upstream HTTP errors before entering streaming paths.
	// Without this, streaming handlers silently produce empty responses on 4xx/5xx.
	if httpResp.StatusCode >= 400 {
		bodyBytes, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		recordUpstreamErrorBody(info, bodyBytes)
		errMsg := truncateStr(string(bodyBytes), 500)
		logger.Request(info.RequestID).Error("upstream error",
			logger.Fields{"status": httpResp.StatusCode, "code": logger.CodeRelayUpstreamError, "error": info.redactLog(errMsg)})
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), fmt.Errorf("upstream returned %d", httpResp.StatusCode))
		recordChannelStats(info, info.OriginModel)
		c.JSON(httpResp.StatusCode, map[string]any{"error": map[string]any{"message": errMsg, "type": "upstream_error"}})
		return nil
	}

	if info.IsStream {
		var streamErr error
		handled := true
		switch a := adaptor.(type) {
		case *OpenAIAdaptor:
			streamErr = a.streamResponse(c, httpResp, info)
		case *ClaudeToOpenAIAdaptor:
			streamErr = a.streamClaudeResponse(c, httpResp, info)
		case *GeminiToOpenAIAdaptor:
			streamErr = a.streamGeminiResponse(c, httpResp, info)
		case *OpenAIToGeminiAdaptor:
			streamErr = a.streamGeminiToOpenAI(c, httpResp, info)
		case *ResponsesAdaptor:
			streamErr = a.streamChatToResponses(c, httpResp, info)
		case *ResponsesToClaudeAdaptor:
			streamErr = a.streamClaudeToResponses(c, httpResp, info)
		default:
			handled = false
		}
		if handled {
			if streamErr != nil {
				if info.UpstreamErrorType == "" {
					info.UpstreamErrorType = classifyStreamError(streamErr)
				}
				recordChannelStats(info, info.OriginModel)
				// If nothing was written yet the outer retry loop (or its final
				// failure block) owns logging this attempt.
				if c.Writer.Written() {
					logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), streamErr)
				}
				return streamErr
			}
			logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
			recordChannelStats(info, info.OriginModel)
			return nil
		}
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
		recordChannelStats(info, info.OriginModel)
		return nil
	}

	if raw, ok := result.(json.RawMessage); ok {
		if info.InputTokens == 0 {
			info.InputTokens = info.EnsurePreCountTokens()
		}
		storeResponseCache(c, info, httpResp.StatusCode, "application/json", raw)
		logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
		recordChannelStats(info, info.OriginModel)
		c.Data(httpResp.StatusCode, "application/json", raw)
		return nil
	}

	if r, ok := result.(map[string]any); ok {
		applyUsageFromResponseMap(&info.TokenUsage, r)
	}

	// Fallback to pre-counted tokens if upstream didn't return usage
	if info.InputTokens == 0 {
		info.InputTokens = info.EnsurePreCountTokens()
	}
	if responseCacheWritable(info) {
		if cacheBody, err := json.Marshal(result); err == nil {
			storeResponseCache(c, info, httpResp.StatusCode, "application/json", cacheBody)
			logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
			recordChannelStats(info, info.OriginModel)
			c.Data(httpResp.StatusCode, "application/json; charset=utf-8", cacheBody)
			return nil
		}
	}

	logRelayResponse(info, adaptor, httpResp.StatusCode, time.Since(startTime), nil)
	recordChannelStats(info, info.OriginModel)
	c.JSON(httpResp.StatusCode, result)
	return nil
}
