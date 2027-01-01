package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/metrics"
	"github.com/llm-proxy/proxy"
	"github.com/llm-proxy/relay/constant"
)

func isNonChatPassthroughMode(mode int) bool {
	switch mode {
	case constant.RelayModeCompletions,
		constant.RelayModeEmbeddings,
		constant.RelayModeModerations,
		constant.RelayModeImagesGenerations,
		constant.RelayModeImagesEdits,
		constant.RelayModeEdits,
		constant.RelayModeAudioSpeech,
		constant.RelayModeAudioTranscription,
		constant.RelayModeAudioTranslation,
		constant.RelayModeRerank:
		return true
	}
	return false
}

type multipartPart struct {
	header map[string][]string
	data   []byte
}

// extractAndRewriteModel pulls the model field from a JSON or multipart body
// and, when it resolves to an alias, rewrites it while preserving every other
// field and file part.
func extractAndRewriteModel(body []byte, contentType string) (model string, stream bool, outBody []byte, outContentType string, err error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		// Lightweight probe first: most requests have no model alias, so we
		// avoid materializing the full map unless a rewrite is required.
		// RawMessage keeps non-string model / non-bool stream values from
		// failing the request, matching the previous map-based behavior.
		var probe struct {
			Model  json.RawMessage `json:"model"`
			Stream json.RawMessage `json:"stream"`
		}
		if err := json.Unmarshal(body, &probe); err != nil {
			return "", false, body, contentType, err
		}
		if len(probe.Model) > 0 {
			_ = json.Unmarshal(probe.Model, &model)
		}
		if len(probe.Stream) > 0 {
			_ = json.Unmarshal(probe.Stream, &stream)
		}
		resolved := channel.ResolveModelAlias(model)
		if model != "" && resolved != model {
			var req map[string]any
			if err := json.Unmarshal(body, &req); err != nil {
				return "", stream, body, contentType, err
			}
			req["model"] = resolved
			b, err := json.Marshal(req)
			if err != nil {
				return model, stream, body, contentType, err
			}
			return model, stream, b, contentType, nil
		}
		return model, stream, body, contentType, nil
	}

	mediaType, params, parseErr := mime.ParseMediaType(contentType)
	if parseErr != nil || !strings.HasPrefix(mediaType, "multipart/") || params["boundary"] == "" {
		outContentType = contentType
		if outContentType == "" {
			outContentType = "application/json"
		}
		return "", false, body, outContentType, nil
	}
	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var parts []multipartPart
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", false, body, contentType, err
		}
		data, err := io.ReadAll(part)
		part.Close()
		if err != nil {
			return "", false, body, contentType, err
		}
		if part.FormName() == "model" && model == "" {
			model = strings.TrimSpace(string(data))
		}
		header := make(map[string][]string, len(part.Header))
		for k, v := range part.Header {
			header[k] = append([]string(nil), v...)
		}
		parts = append(parts, multipartPart{header: header, data: data})
	}

	resolved := channel.ResolveModelAlias(model)
	if model == "" || resolved == model {
		return model, false, body, contentType, nil
	}
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for _, p := range parts {
		header := make(textproto.MIMEHeader, len(p.header))
		for k, v := range p.header {
			header[k] = v
		}
		disposition := header.Get("Content-Disposition")
		_, dispParams, _ := mime.ParseMediaType(disposition)
		partWriter, err := writer.CreatePart(header)
		if err != nil {
			return model, false, body, contentType, err
		}
		data := p.data
		if dispParams["name"] == "model" {
			data = []byte(resolved)
		}
		if _, err := partWriter.Write(data); err != nil {
			return model, false, body, contentType, err
		}
	}
	if err := writer.Close(); err != nil {
		return model, false, body, contentType, err
	}
	return model, false, buf.Bytes(), writer.FormDataContentType(), nil
}

func buildPassthroughURL(baseURL, path, rawQuery string) string {
	base := strings.TrimRight(baseURL, "/")
	trimmedPath := path
	switch {
	case strings.HasSuffix(base, "/v1") && strings.HasPrefix(trimmedPath, "/v1/"):
		trimmedPath = strings.TrimPrefix(trimmedPath, "/v1")
	case strings.HasSuffix(base, "/v1beta") && strings.HasPrefix(trimmedPath, "/v1beta/"):
		trimmedPath = strings.TrimPrefix(trimmedPath, "/v1beta")
	}
	url := base + trimmedPath
	if rawQuery != "" {
		url += "?" + rawQuery
	}
	return url
}

func setupPassthroughHeaders(req *http.Request, c *gin.Context, ch *config.ChannelConfig, contentType string) {
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	} else if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, name := range []string{"Accept", "OpenAI-Organization", "OpenAI-Project", "OpenAI-Beta", "Anthropic-Version", "Anthropic-Beta"} {
		if v := c.GetHeader(name); v != "" {
			req.Header.Set(name, v)
		}
	}
	format := ch.Format
	switch format {
	case "claude", "claude_to_openai":
		if ch.APIKey != "" {
			req.Header.Set("x-api-key", ch.APIKey)
		}
		if req.Header.Get("Anthropic-Version") == "" {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
	case "gemini", "gemini_to_openai", "openai_to_gemini":
		if ch.APIKey != "" {
			req.Header.Set("x-goog-api-key", ch.APIKey)
		}
	default:
		if ch.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+ch.APIKey)
		}
	}
	for k, v := range ch.Headers {
		req.Header.Set(k, v)
	}
}

// RelayPassthroughHandler forwards non-chat OpenAI-compatible endpoints
// (embeddings, images, audio, rerank, moderations, legacy completions) without
// protocol conversion while applying routing, auth, retries and accounting.
func RelayPassthroughHandler(c *gin.Context) {
	startTime := time.Now()
	cfg, policy := currentConfigSnapshot()
	if cfg == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "relay not configured"})
		return
	}
	metrics.IncInFlight()
	defer metrics.DecInFlight()

	path := c.Request.URL.Path
	mode := constant.Path2RelayMode(path)
	info := &RelayInfo{
		Mode:           mode,
		Endpoint:       path,
		Method:         c.Request.Method,
		Format:         "openai",
		UpstreamFormat: "openai",
		ClientIP:       c.ClientIP(),
		UserAgent:      c.Request.UserAgent(),
		IsStream:       c.GetHeader("Accept") == "text/event-stream" || c.GetHeader("Accept") == "text/event-stream, */*",
		RequestID:      generateRequestID(),
		StartTime:      startTime,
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

	const maxBodyBytes = 64 << 20
	if c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBodyBytes)
	}
	rawBody, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large or unreadable"})
		return
	}
	rawBody, err = prepareSensitiveRequest(info, rawBody)
	if err != nil {
		writeSensitiveLimitError(c, err)
		return
	}
	restoreSensitiveWriter := installSensitiveResponseWriter(c, info)
	defer restoreSensitiveWriter()
	contentType := c.GetHeader("Content-Type")
	model, stream, body, upstreamContentType, err := extractAndRewriteModel(rawBody, contentType)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to parse request: " + err.Error()})
		return
	}
	info.OriginModel = model
	info.UpstreamModel = channel.ResolveModelAlias(model)
	if stream {
		info.IsStream = true
	}

	clientAPIKey := extractClientAPIKey(c)
	info.ClientAPIKey = clientAPIKey
	if clientAPIKey != "" && !channel.IsKeyRecognized(clientAPIKey) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid API key"})
		return
	}
	if cfg.RequireValidKey && (clientAPIKey == "" || !channel.IsKeyRecognized(clientAPIKey)) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "API key required"})
		return
	}

	candidates, akCfg, akName := channel.ResolveChannelCandidates(clientAPIKey, model)
	akConfig = akCfg
	if akName != "" {
		info.ClientAPIKeyName = akName
	}
	if akConfig != nil && model != "" {
		if err := channel.CheckAPIKeyModelPermission(akConfig, model); err != nil {
			c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
			return
		}
	}

	var explicitCh *config.ChannelConfig
	if name := c.GetHeader("X-Channel"); name != "" {
		explicitCh = channel.GetByName(name)
	}
	if explicitCh == nil {
		if targetFormat := c.GetHeader("X-Target-Format"); targetFormat != "" {
			explicitCh = channel.GetByFormat(targetFormat)
		}
	}
	if explicitCh != nil {
		rest := make([]*config.ChannelConfig, 0, len(candidates))
		for _, ch := range candidates {
			if ch.Name != explicitCh.Name {
				rest = append(rest, ch)
			}
		}
		candidates = append([]*config.ChannelConfig{explicitCh}, channel.OrderChannels(rest, model, cfg.Routing.Strategy)...)
	} else {
		if len(candidates) == 0 {
			if def := channel.GetDefault(); def != nil {
				candidates = []*config.ChannelConfig{def}
			}
		}
		candidates = channel.OrderChannels(candidates, model, cfg.Routing.Strategy)
	}
	if len(candidates) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no channel configured"})
		return
	}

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

	if !cfg.Retry.Enabled {
		candidates = candidates[:1]
	}
	prepareResponseCache(c, info, cfg, rawBody, model)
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
		info.LastUpstreamStatusCode = 0
		resetTokenUsage(&info.TokenUsage)
		info.RetryAfter = 0
		info.UpstreamErrorType = ""
		info.UpstreamErrorCode = ""
		info.AttemptStartTime = time.Time{}
		info.AuditWritten = false
		info.ChannelName = ch.Name
		info.APIKey = ch.APIKey
		info.BaseURL = ch.BaseURL
		info.CustomHeaders = ch.Headers

		cb := getModelCircuitBreaker(ch.Name, model)
		if cb != nil {
			allowed := cb.Allow()
			metrics.SetCircuitBreakerState(ch.Name, model, cb.State())
			if !allowed {
				lastErr = fmt.Errorf("circuit breaker open for channel %s", ch.Name)
				continue
			}
		}
		if !channel.TryAcquireChannel(ch.Name) {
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
		upstreamURL := buildPassthroughURL(ch.BaseURL, path, c.Request.URL.RawQuery)
		httpReq, reqErr := newUpstreamRequest(c, c.Request.Method, upstreamURL, bytes.NewReader(body))
		if reqErr == nil {
			setupPassthroughHeaders(httpReq, c, ch, upstreamContentType)
		}
		var httpResp *http.Response
		if reqErr == nil {
			client := proxy.GetClientWithTimeout(getRequestTimeout())
			httpResp, reqErr = client.Do(httpReq)
		}
		if reqErr != nil {
			channel.ReleaseChannel(ch.Name)
			attemptDur := time.Since(attemptStart)
			info.UpstreamDuration += attemptDur
			info.AttemptStartTime = time.Time{}
			info.UpstreamErrorType = classifyRelayError(reqErr)
			if cb != nil {
				cb.RecordFailure()
				metrics.SetCircuitBreakerState(ch.Name, model, cb.State())
			}
			metrics.ObserveUpstream(ch.Name, model, 0, attemptDur)
			lastErr = reqErr
			if isContextCanceled(c) || !cfg.Retry.Enabled || attempt >= maxAttempts-1 {
				break
			}
			info.RetryCount++
			metrics.RecordRetry(ch.Name, retryReason(reqErr, 0))
			delay := policy.delay(attempt, 0)
			waitStart := time.Now()
			if !sleepWithContext(c.Request.Context(), delay) {
				return
			}
			info.QueueDuration += time.Since(waitStart)
			continue
		}
		info.LastUpstreamStatusCode = httpResp.StatusCode

		// Retryable status: do not write to the client yet.
		if httpResp.StatusCode >= 400 && cfg.Retry.Enabled &&
			policy.retryableStatus(httpResp.StatusCode) && attempt < maxAttempts-1 {
			info.RetryAfter = parseRetryAfter(httpResp.Header.Get("Retry-After"), time.Now())
			bodyBytes, _ := io.ReadAll(io.LimitReader(httpResp.Body, 64<<10))
			httpResp.Body.Close()
			recordUpstreamErrorBody(info, bodyBytes)
			channel.ReleaseChannel(ch.Name)
			attemptDur := time.Since(attemptStart)
			info.UpstreamDuration += attemptDur
			info.AttemptStartTime = time.Time{}
			if cb != nil {
				cb.RecordFailure()
				metrics.SetCircuitBreakerState(ch.Name, model, cb.State())
			}
			metrics.ObserveUpstream(ch.Name, model, httpResp.StatusCode, attemptDur)
			lastErr = fmt.Errorf("upstream returned %d", httpResp.StatusCode)
			info.RetryCount++
			metrics.RecordRetry(ch.Name, strconv.Itoa(httpResp.StatusCode))
			logger.Request(info.RequestID).Warn("passthrough retry",
				logger.Fields{"channel": ch.Name, "status": httpResp.StatusCode})
			waitStart := time.Now()
			if !sleepWithContext(c.Request.Context(), policy.delay(attempt, info.RetryAfter)) {
				return
			}
			info.QueueDuration += time.Since(waitStart)
			continue
		}

		writeErr := forwardPassthroughResponse(c, httpResp, info)
		channel.ReleaseChannel(ch.Name)
		attemptDur := time.Since(attemptStart)
		info.UpstreamDuration += attemptDur
		info.AttemptStartTime = time.Time{}
		metrics.ObserveUpstream(ch.Name, model, info.LastUpstreamStatusCode, attemptDur)
		if cb != nil {
			if info.LastUpstreamStatusCode >= 500 {
				cb.RecordFailure()
			} else {
				cb.RecordSuccess()
			}
			metrics.SetCircuitBreakerState(ch.Name, model, cb.State())
		}
		recordChannelStats(info, model)
		if writeErr != nil {
			lastErr = writeErr
			logRelayResponse(info, nil, info.LastUpstreamStatusCode, time.Since(startTime), writeErr)
			return
		}
		logRelayResponse(info, nil, info.LastUpstreamStatusCode, time.Since(startTime), nil)
		return
	}

	if isContextCanceled(c) {
		return
	}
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

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func forwardPassthroughResponse(c *gin.Context, resp *http.Response, info *RelayInfo) error {
	defer resp.Body.Close()
	contentType := resp.Header.Get("Content-Type")
	for _, h := range []string{"Content-Type", "Cache-Control", "X-Request-Id", "X-Accel-Buffering"} {
		if v := resp.Header.Get(h); v != "" {
			c.Header(h, v)
		}
	}

	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		info.IsStream = true
		c.Header("Cache-Control", "no-cache")
		c.Header("X-Accel-Buffering", "no")
		c.Status(resp.StatusCode)
		flusher, _ := c.Writer.(http.Flusher)
		buf := make([]byte, 32*1024)
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				if !info.FirstTokenRecorded {
					info.FirstTokenTime = time.Now()
					info.FirstTokenRecorded = true
				}
				if _, writeErr := c.Writer.Write(buf[:n]); writeErr != nil {
					return writeErr
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				return readErr
			}
		}
		return nil
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var parsed map[string]any
	if json.Unmarshal(body, &parsed) == nil {
		applyUsageFromResponseMap(&info.TokenUsage, parsed)
	}
	if resp.StatusCode >= 400 {
		recordUpstreamErrorBody(info, body)
	}
	if contentType == "" {
		contentType = "application/json"
	}
	storeResponseCache(c, info, resp.StatusCode, contentType, body)
	c.Data(resp.StatusCode, contentType, body)
	return nil
}
