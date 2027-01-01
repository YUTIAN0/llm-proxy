package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/llm-proxy/logger"
)

func isDebugEnabled() bool {
	return logger.IsDebug()
}

func debugLog(format string, v ...any) {
	if isDebugEnabled() {
		logger.Debug(fmt.Sprintf(format, v...))
	}
}

func logClientSSE(info *RelayInfo, event string, data []byte) {
	if isDebugEnabled() {
		logger.Debug("client SSE event",
			logger.Fields{"event": event, "data": debugStringForLog(info, string(data), 500)})
	}
}

func (info *RelayInfo) effectiveUpstreamDuration() time.Duration {
	if info == nil {
		return 0
	}
	d := info.UpstreamDuration
	if !info.AttemptStartTime.IsZero() {
		d += time.Since(info.AttemptStartTime)
	}
	return d
}

func clientFormatLabel(format string) string {
	switch format {
	case "", "openai", "openai_to_gemini":
		return "OpenAI Compatible"
	case "claude":
		return "Claude Messages"
	case "gemini", "gemini_to_openai":
		return "Google Gemini"
	case "responses", "responses_to_claude":
		return "OpenAI Responses"
	case "responses_compact":
		return "OpenAI Responses Compact"
	default:
		return format
	}
}

func upstreamFormatForAdaptor(adaptor Adaptor) string {
	switch adaptor.(type) {
	case *ResponsesPassthroughAdaptor:
		return "responses"
	case *ResponsesCompactAdaptor:
		return "responses_compact"
	case *ResponsesToClaudeAdaptor:
		return "claude"
	case *OpenAIToGeminiAdaptor:
		return "gemini"
	case *ResponsesAdaptor, *OpenAIAdaptor, *ClaudeToOpenAIAdaptor, *GeminiToOpenAIAdaptor:
		return "openai"
	}
	return ""
}

func resolveUpstreamFormat(info *RelayInfo, adaptor Adaptor) string {
	if info != nil && info.UpstreamFormat != "" {
		return info.UpstreamFormat
	}
	return upstreamFormatForAdaptor(adaptor)
}

func upstreamFormatLabel(format string) string {
	switch format {
	case "", "openai":
		return "OpenAI Compatible"
	case "claude":
		return "Claude Messages"
	case "gemini":
		return "Google Gemini"
	case "responses":
		return "OpenAI Responses"
	case "responses_compact":
		return "OpenAI Responses Compact"
	default:
		return format
	}
}

func logRelayResponse(info *RelayInfo, adaptor Adaptor, statusCode int, duration time.Duration, err error) {
	// Calculate first token latency if recorded
	if info.FirstTokenRecorded && !info.FirstTokenTime.IsZero() {
		info.FirstTokenLatency = info.FirstTokenTime.Sub(info.StartTime)
	}

	if logger.InfoEnabled() {
		upstreamFormat := resolveUpstreamFormat(info, adaptor)
		formatPair := fmt.Sprintf("%s->%s", clientFormatLabel(info.Format), upstreamFormatLabel(upstreamFormat))

		apiKeyTag := info.ClientAPIKeyName
		if apiKeyTag == "" {
			apiKeyTag = maskAPIKey(info.ClientAPIKey)
		}

		modelTag := info.OriginModel
		if info.UpstreamModel != "" && info.UpstreamModel != info.OriginModel {
			modelTag = info.OriginModel + "->" + info.UpstreamModel
		}

		fields := logger.Fields{
			"format":     formatPair,
			"channel":    info.ChannelName,
			"model":      modelTag,
			"status":     statusCode,
			"in_tokens":  info.InputTokens,
			"out_tokens": info.OutputTokens,
			"duration":   duration,
			"api_key":    apiKeyTag,
		}
		if info.Endpoint != "" {
			fields["endpoint"] = info.Endpoint
		}
		if info.Method != "" {
			fields["method"] = info.Method
		}
		if info.UpstreamModel != "" {
			fields["upstream_model"] = info.UpstreamModel
		}
		if info.CacheReadTokens > 0 {
			fields["cache_read_tokens"] = info.CacheReadTokens
		}
		if info.CacheCreationTokens > 0 {
			fields["cache_creation_tokens"] = info.CacheCreationTokens
		}
		if info.ReasoningTokens > 0 {
			fields["reasoning_tokens"] = info.ReasoningTokens
		}
		if info.RetryCount > 0 {
			fields["retry_count"] = info.RetryCount
		}
		if len(info.AttemptedChannels) > 0 {
			fields["attempted_channels"] = strings.Join(info.AttemptedChannels, ",")
		}
		if up := info.effectiveUpstreamDuration(); up > 0 {
			fields["upstream_ms"] = up.Milliseconds()
		}
		if info.QueueDuration > 0 {
			fields["queue_ms"] = info.QueueDuration.Milliseconds()
		}
		if info.UpstreamErrorType != "" {
			fields["error_type"] = info.UpstreamErrorType
		}
		if info.UpstreamErrorCode != "" {
			fields["error_code"] = info.UpstreamErrorCode
		}
		if info.ResponseCache != "" {
			fields["response_cache"] = info.ResponseCache
		}
		if info.PromptCacheInjected > 0 {
			fields["prompt_cache_injected"] = info.PromptCacheInjected
		}
		if info.AgentType != "" {
			fields["agent"] = info.AgentType
		}
		if info.AgentVersion != "" {
			fields["agent_version"] = info.AgentVersion
		}
		if info.UpstreamRequestID != "" {
			fields["upstream_request_id"] = info.UpstreamRequestID
		}

		if info.IsStream {
			fields["stream"] = true
		}

		if info.FirstTokenLatency > 0 {
			fields["first_token_ms"] = info.FirstTokenLatency.Milliseconds()
		}

		if err != nil {
			fields["error"] = redactLogText(info, err.Error())
		}

		logger.Request(info.RequestID).Info("relay request", fields)
	}

	// Also write audit log
	if currentAuditFile() != "" || logger.HasAuditSink() {
		writeAuditLog(info, adaptor, statusCode, duration, err)
	}
}

func writeAuditLog(info *RelayInfo, adaptor Adaptor, statusCode int, duration time.Duration, err error) {
	auditFormat := info.Format
	if auditFormat == "" {
		auditFormat = "openai"
	}
	entry := logger.AuditEntry{
		RequestID:                info.RequestID,
		Timestamp:                time.Now().Format(time.RFC3339),
		Endpoint:                 info.Endpoint,
		Method:                   info.Method,
		Format:                   auditFormat,
		UpstreamFormat:           resolveUpstreamFormat(info, adaptor),
		ClientIP:                 info.ClientIP,
		UserAgent:                info.UserAgent,
		APIKeyName:               info.ClientAPIKeyName,
		ChannelName:              info.ChannelName,
		Model:                    info.OriginModel,
		UpstreamModel:            info.UpstreamModel,
		InTokens:                 info.InputTokens,
		OutTokens:                info.OutputTokens,
		TotalTokens:              totalTokensFor(&info.TokenUsage),
		CacheReadTokens:          info.CacheReadTokens,
		CacheCreationTokens:      info.CacheCreationTokens,
		CacheCreation5MTokens:    info.CacheCreation5MTokens,
		CacheCreation1HTokens:    info.CacheCreation1HTokens,
		ReasoningTokens:          info.ReasoningTokens,
		InputAudioTokens:         info.InputAudioTokens,
		InputImageTokens:         info.InputImageTokens,
		InputTextTokens:          info.InputTextTokens,
		OutputAudioTokens:        info.OutputAudioTokens,
		OutputTextTokens:         info.OutputTextTokens,
		AcceptedPredictionTokens: info.AcceptedPredictionTokens,
		RejectedPredictionTokens: info.RejectedPredictionTokens,
		ToolUsePromptTokens:      info.ToolUsePromptTokens,
		RetryCount:               info.RetryCount,
		AttemptedChannels:        append([]string(nil), info.AttemptedChannels...),
		UpstreamDurationMS:       info.effectiveUpstreamDuration().Milliseconds(),
		QueueDurationMS:          info.QueueDuration.Milliseconds(),
		UpstreamErrorType:        info.UpstreamErrorType,
		UpstreamErrorCode:        info.UpstreamErrorCode,
		Duration:                 duration.Milliseconds(),
		FirstTokenMS:             0,
		IsStream:                 info.IsStream,
		StatusCode:               statusCode,
		ResponseCache:            info.ResponseCache,
	}
	if len(info.CacheTokensDetails) > 0 {
		entry.CacheTokensByModality = make(map[string]int, len(info.CacheTokensDetails))
		for k, v := range info.CacheTokensDetails {
			entry.CacheTokensByModality[k] = v
		}
	}
	if len(info.ThoughtsTokensDetails) > 0 {
		entry.ThoughtsTokensByModality = make(map[string]int, len(info.ThoughtsTokensDetails))
		for k, v := range info.ThoughtsTokensDetails {
			entry.ThoughtsTokensByModality[k] = v
		}
	}
	if info.FirstTokenLatency > 0 {
		entry.FirstTokenMS = info.FirstTokenLatency.Milliseconds()
	}
	if err != nil {
		entry.Error = redactLogText(info, err.Error())
	}
	_ = logger.WriteAudit(entry, currentAuditFile())
	info.AuditWritten = true
}

// parseUpstreamErrorFields extracts error type, code and message from common
// OpenAI / Claude / Gemini error response shapes.
func parseUpstreamErrorFields(body []byte) (errType, errCode, message string) {
	var root map[string]any
	if len(body) == 0 || json.Unmarshal(body, &root) != nil {
		return "", "", ""
	}
	if errObj, ok := root["error"].(map[string]any); ok {
		if s, ok := errObj["type"].(string); ok {
			errType = s
		}
		if errType == "" {
			if s, ok := errObj["status"].(string); ok {
				errType = s
			}
		}
		if v, ok := errObj["code"]; ok && v != nil {
			errCode = fmt.Sprint(v)
		}
		if s, ok := errObj["message"].(string); ok {
			message = s
		} else if v, ok := errObj["message"]; ok && v != nil {
			message = fmt.Sprint(v)
		}
		return errType, errCode, message
	}
	if s, ok := root["error"].(string); ok {
		message = s
	}
	if s, ok := root["type"].(string); ok && s != "error" {
		errType = s
	}
	if v, ok := root["code"]; ok && v != nil {
		errCode = fmt.Sprint(v)
	}
	if message == "" {
		if s, ok := root["message"].(string); ok {
			message = s
		}
	}
	return errType, errCode, message
}

// recordUpstreamErrorBody parses an upstream error body and stores its type
// and code on the relay info for logging and audit entries.
func recordUpstreamErrorBody(info *RelayInfo, body []byte) {
	if info == nil {
		return
	}
	errType, errCode, _ := parseUpstreamErrorFields(body)
	if errType == "" {
		errType = "upstream_error"
	}
	info.UpstreamErrorType = errType
	info.UpstreamErrorCode = errCode
}

func classifyRelayError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "network"
}

func classifyStreamError(err error) string {
	kind := classifyRelayError(err)
	if kind == "network" {
		return "stream_error"
	}
	return kind
}

// maskAPIKey redacts an API key so raw credentials never appear in logs.
func maskAPIKey(key string) string {
	if key == "" {
		return "(none)"
	}
	if len(key) <= 8 {
		return "***"
	}
	return key[:3] + "..." + key[len(key)-4:]
}
