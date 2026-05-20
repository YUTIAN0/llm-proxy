package relay

import (
	"fmt"
	"strings"
	"time"

	"github.com/llm-proxy/logger"
)

var debugLogger = logger.Logger{}

func isDebugEnabled() bool {
	return logger.IsDebug()
}

func debugLog(format string, v ...any) {
	if isDebugEnabled() {
		logger.Debug(fmt.Sprintf(format, v...))
	}
}

func logClientSSE(event string, data []byte) {
	if isDebugEnabled() {
		debugData := string(data)
		if len(debugData) > 500 {
			debugData = debugData[:500] + "..."
		}
		logger.Debug("client SSE event",
			logger.Fields{"event": event, "data": debugData})
	}
}

func logRelayResponse(info *RelayInfo, adaptor Adaptor, statusCode int, duration time.Duration, err error) {
	// Calculate first token latency if recorded
	if info.FirstTokenRecorded && !info.FirstTokenTime.IsZero() {
		info.FirstTokenLatency = info.FirstTokenTime.Sub(info.StartTime)
	}

	var clientFormat, upstreamFormat string
	switch info.Format {
	case "claude":
		clientFormat = "Claude Messages"
		upstreamFormat = "OpenAI Compatible"
	case "gemini", "gemini_to_openai":
		clientFormat = "Google Gemini"
		upstreamFormat = "OpenAI Compatible"
	default:
		clientFormat = "OpenAI Compatible"
		upstreamFormat = "OpenAI Compatible"
	}

	apiKeyTag := info.ClientAPIKeyName
	if apiKeyTag == "" {
		apiKeyTag = info.ClientAPIKey
	}

	modelTag := info.OriginModel
	if info.UpstreamModel != "" && info.UpstreamModel != info.OriginModel {
		modelTag = info.OriginModel + "->" + info.UpstreamModel
	}

	fields := logger.Fields{
		"format":    fmt.Sprintf("%s->%s", clientFormat, upstreamFormat),
		"channel":   info.ChannelName,
		"model":     modelTag,
		"status":    statusCode,
		"in_tokens": info.InputTokens,
		"out_tokens": info.OutputTokens,
		"duration":  duration,
		"api_key":   apiKeyTag,
	}

	if info.IsStream {
		fields["stream"] = true
	}

	if info.FirstTokenLatency > 0 {
		fields["first_token_ms"] = info.FirstTokenLatency.Milliseconds()
	}

	if err != nil {
		fields["error"] = err.Error()
	}

	rl := logger.Request(info.RequestID)
	rl.Info("relay request", fields)

	// Also write audit log
	if globalCfg != nil && globalCfg.Log.AuditFile != "" {
		writeAuditLog(info, statusCode, duration, err)
	}
}

func writeAuditLog(info *RelayInfo, statusCode int, duration time.Duration, err error) {
	entry := logger.AuditEntry{
		RequestID:    info.RequestID,
		Timestamp:    time.Now().Format(time.RFC3339),
		APIKeyName:   info.ClientAPIKeyName,
		ChannelName:  info.ChannelName,
		Model:        info.OriginModel,
		InTokens:     info.InputTokens,
		OutTokens:    info.OutputTokens,
		Duration:     duration.Milliseconds(),
		FirstTokenMS: 0,
		IsStream:     info.IsStream,
		StatusCode:   statusCode,
	}
	if info.FirstTokenLatency > 0 {
		entry.FirstTokenMS = info.FirstTokenLatency.Milliseconds()
	}
	if err != nil {
		entry.Error = err.Error()
	}
	logger.WriteAudit(entry, globalCfg.Log.AuditFile)
}

// extractModelFromPath extracts model name from Gemini-style URL paths.
//nolint:unused
func extractModelFromPath(fullPath string) string {
	path := fullPath
	for _, prefix := range []string{"/v1beta/", "/v1/"} {
		if strings.HasPrefix(path, prefix) {
			path = strings.TrimPrefix(path, prefix)
			break
		}
	}
	path = strings.TrimPrefix(path, "models/")
	if idx := strings.LastIndex(path, ":"); idx > 0 {
		return path[:idx]
	}
	return path
}