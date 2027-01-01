package relay

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/metrics"
	"github.com/llm-proxy/service"
)

func isCountTokensPath(path string) bool {
	if path == "/v1/messages/count_tokens" {
		return true
	}
	if strings.HasSuffix(path, ":countTokens") && strings.Contains(path, "/models/") {
		return true
	}
	return false
}

func isGeminiCountTokensPath(path string) bool {
	return strings.HasSuffix(path, ":countTokens") && strings.Contains(path, "/models/")
}

func geminiModelFromPath(path string) string {
	idx := strings.Index(path, "/models/")
	if idx < 0 {
		return ""
	}
	rest := path[idx+len("/models/"):]
	if colon := strings.Index(rest, ":"); colon >= 0 {
		return rest[:colon]
	}
	return rest
}

// RelayCountTokensHandler implements Claude /v1/messages/count_tokens and Gemini
// /v1beta/models/{model}:countTokens locally without contacting an upstream.
func RelayCountTokensHandler(c *gin.Context) {
	startTime := time.Now()
	path := c.Request.URL.Path
	gemini := isGeminiCountTokensPath(path)
	format := "claude"
	if gemini {
		format = "gemini"
	}
	cfg, _ := currentConfigSnapshot()
	if cfg == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "relay not configured"})
		return
	}
	if c.Request.Method != http.MethodPost {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "method not allowed"})
		return
	}
	metrics.IncInFlight()
	defer metrics.DecInFlight()

	requestID := resolveRequestID(c)
	info := &RelayInfo{
		Endpoint:  path,
		Method:    c.Request.Method,
		Format:    format,
		ClientIP:  c.ClientIP(),
		UserAgent: c.Request.UserAgent(),
		RequestID: requestID,
		StartTime: startTime,
	}
	c.Header("X-Request-ID", requestID)
	endpoint := endpointLabel(path)
	defer func() {
		metrics.ObserveRequest(endpoint, c.Writer.Status(), time.Since(startTime))
		metrics.ObserveModelRequest(info.OriginModel, info.ChannelName, c.Writer.Status(), time.Since(startTime), info.ResponseCache)
	}()
	if !applyHeaderPolicy(c, info) {
		return
	}

	const maxBodyBytes = 64 << 20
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

	var model string
	if gemini {
		model = geminiModelFromPath(path)
		if model == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "model is required"})
			return
		}
	} else {
		var probe struct {
			Model  json.RawMessage `json:"model"`
			Stream json.RawMessage `json:"stream"`
		}
		if err := json.Unmarshal(body, &probe); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body: " + err.Error()})
			return
		}
		var m string
		if json.Unmarshal(probe.Model, &m) == nil {
			model = m
		}
	}
	// Ensure the body is a JSON object for both formats.
	var bodyCheck map[string]any
	if err := json.Unmarshal(body, &bodyCheck); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body: " + err.Error()})
		return
	}
	info.OriginModel = model
	info.UpstreamModel = resolveUpstreamModel(info, model)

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
	_, akCfg, akName := channel.ResolveChannelCandidates(clientAPIKey, model)
	if akName != "" {
		info.ClientAPIKeyName = akName
	}
	if akCfg != nil && model != "" {
		if err := channel.CheckAPIKeyModelPermission(akCfg, model); err != nil {
			c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
			return
		}
	}
	if akCfg != nil {
		if err := channel.CheckAPIKeyLimits(clientAPIKey, akCfg); err != nil {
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

	tmpInfo := &RelayInfo{
		Format:      format,
		OriginModel: model,
		RequestID:   requestID,
		StartTime:   startTime,
	}
	var converted any
	if gemini {
		converted, err = (&GeminiToOpenAIAdaptor{}).ConvertRequest(c, tmpInfo, body)
	} else {
		converted, err = (&ClaudeToOpenAIAdaptor{}).ConvertRequest(c, tmpInfo, body)
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to parse request: " + err.Error()})
		return
	}
	tokens := countConvertedTokens(converted)
	if akCfg != nil {
		channel.RecordAPIKeyUsage(akCfg.Key, channel.UsageStats{InputTokens: tokens})
	}
	if gemini {
		info.UpstreamModel = tmpInfo.UpstreamModel
		c.JSON(http.StatusOK, gin.H{"totalTokens": tokens})
	} else {
		info.UpstreamModel = tmpInfo.UpstreamModel
		c.JSON(http.StatusOK, gin.H{"input_tokens": tokens})
	}
	logRelayResponse(info, nil, http.StatusOK, time.Since(startTime), nil)
}

func countConvertedTokens(converted any) int {
	switch req := converted.(type) {
	case *dto.OpenAIChatRequest:
		if req != nil {
			return service.CountRequestTokens(req)
		}
	case map[string]any:
		return service.CountRequestMapTokens(req)
	}
	raw, err := json.Marshal(converted)
	if err != nil {
		return 0
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return 0
	}
	return service.CountRequestMapTokens(m)
}
