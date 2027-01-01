package logger

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// TokenDetailStats carries fine-grained token breakdowns aggregated alongside
// normalized totals. It is embedded in report structs so JSON fields flatten.
type TokenDetailStats struct {
	InputAudioTokens         int            `json:"input_audio_tokens,omitempty"`
	InputImageTokens         int            `json:"input_image_tokens,omitempty"`
	InputTextTokens          int            `json:"input_text_tokens,omitempty"`
	OutputAudioTokens        int            `json:"output_audio_tokens,omitempty"`
	OutputTextTokens         int            `json:"output_text_tokens,omitempty"`
	AcceptedPredictionTokens int            `json:"accepted_prediction_tokens,omitempty"`
	RejectedPredictionTokens int            `json:"rejected_prediction_tokens,omitempty"`
	ToolUsePromptTokens      int            `json:"tool_use_prompt_tokens,omitempty"`
	CacheTokensByModality    map[string]int `json:"cache_tokens_by_modality,omitempty"`
	ThoughtsTokensByModality map[string]int `json:"thoughts_tokens_by_modality,omitempty"`
}

func addTokenDetailStats(dst *TokenDetailStats, e AuditEntry) {
	if dst == nil {
		return
	}
	dst.InputAudioTokens += e.InputAudioTokens
	dst.InputImageTokens += e.InputImageTokens
	dst.InputTextTokens += e.InputTextTokens
	dst.OutputAudioTokens += e.OutputAudioTokens
	dst.OutputTextTokens += e.OutputTextTokens
	dst.AcceptedPredictionTokens += e.AcceptedPredictionTokens
	dst.RejectedPredictionTokens += e.RejectedPredictionTokens
	dst.ToolUsePromptTokens += e.ToolUsePromptTokens
	if len(e.CacheTokensByModality) > 0 {
		if dst.CacheTokensByModality == nil {
			dst.CacheTokensByModality = make(map[string]int)
		}
		for k, v := range e.CacheTokensByModality {
			dst.CacheTokensByModality[k] += v
		}
	}
	if len(e.ThoughtsTokensByModality) > 0 {
		if dst.ThoughtsTokensByModality == nil {
			dst.ThoughtsTokensByModality = make(map[string]int)
		}
		for k, v := range e.ThoughtsTokensByModality {
			dst.ThoughtsTokensByModality[k] += v
		}
	}
}

func (d TokenDetailStats) hasData() bool {
	return d.InputAudioTokens > 0 || d.InputImageTokens > 0 || d.InputTextTokens > 0 ||
		d.OutputAudioTokens > 0 || d.OutputTextTokens > 0 ||
		d.AcceptedPredictionTokens > 0 || d.RejectedPredictionTokens > 0 ||
		d.ToolUsePromptTokens > 0 || len(d.CacheTokensByModality) > 0 ||
		len(d.ThoughtsTokensByModality) > 0
}

// Report represents an aggregated usage report
type Report struct {
	GeneratedAt                time.Time `json:"generated_at"`
	TotalRequests              int       `json:"total_requests"`
	TotalInTokens              int       `json:"total_in_tokens"`
	TotalOutTokens             int       `json:"total_out_tokens"`
	TotalCacheReadTokens       int       `json:"total_cache_read_tokens"`
	TotalCacheCreationTokens   int       `json:"total_cache_creation_tokens"`
	TotalCacheCreation5MTokens int       `json:"total_cache_creation_5m_tokens"`
	TotalCacheCreation1HTokens int       `json:"total_cache_creation_1h_tokens"`
	TotalReasoningTokens       int       `json:"total_reasoning_tokens"`
	CacheHitRate               float64   `json:"cache_hit_rate"`
	ResponseCacheHits          int       `json:"response_cache_hits"`
	TokenDetailStats
	TotalErrors     int              `json:"total_errors"`
	AvgDurationMS   float64          `json:"avg_duration_ms"`
	AvgFirstTokenMS float64          `json:"avg_first_token_ms,omitempty"`
	ByAPIKey        []UsageByAPIKey  `json:"by_api_key"`
	ByModel         []UsageByModel   `json:"by_model"`
	ByChannel       []UsageByChannel `json:"by_channel"`
	ByHour          []UsageByHour    `json:"by_hour"`
}

// UsageByAPIKey holds usage stats per API key
type UsageByAPIKey struct {
	APIKey                string  `json:"api_key"`
	Requests              int     `json:"requests"`
	InTokens              int     `json:"in_tokens"`
	OutTokens             int     `json:"out_tokens"`
	CacheReadTokens       int     `json:"cache_read_tokens"`
	CacheCreationTokens   int     `json:"cache_creation_tokens"`
	CacheCreation5MTokens int     `json:"cache_creation_5m_tokens"`
	CacheCreation1HTokens int     `json:"cache_creation_1h_tokens"`
	CacheHitRate          float64 `json:"cache_hit_rate"`
	ReasoningTokens       int     `json:"reasoning_tokens"`
	TokenDetailStats
	Errors        int   `json:"errors"`
	AvgDurationMS int64 `json:"avg_duration_ms"`
}

// UsageByModel holds usage stats per model
type UsageByModel struct {
	Model                 string  `json:"model"`
	Requests              int     `json:"requests"`
	InTokens              int     `json:"in_tokens"`
	OutTokens             int     `json:"out_tokens"`
	CacheReadTokens       int     `json:"cache_read_tokens"`
	CacheCreationTokens   int     `json:"cache_creation_tokens"`
	CacheCreation5MTokens int     `json:"cache_creation_5m_tokens"`
	CacheCreation1HTokens int     `json:"cache_creation_1h_tokens"`
	CacheHitRate          float64 `json:"cache_hit_rate"`
	ReasoningTokens       int     `json:"reasoning_tokens"`
	TokenDetailStats
	Errors        int   `json:"errors"`
	AvgDurationMS int64 `json:"avg_duration_ms"`
}

// UsageByChannel holds usage stats per channel
type UsageByChannel struct {
	Channel               string  `json:"channel"`
	Requests              int     `json:"requests"`
	InTokens              int     `json:"in_tokens"`
	OutTokens             int     `json:"out_tokens"`
	CacheReadTokens       int     `json:"cache_read_tokens"`
	CacheCreationTokens   int     `json:"cache_creation_tokens"`
	CacheCreation5MTokens int     `json:"cache_creation_5m_tokens"`
	CacheCreation1HTokens int     `json:"cache_creation_1h_tokens"`
	CacheHitRate          float64 `json:"cache_hit_rate"`
	ReasoningTokens       int     `json:"reasoning_tokens"`
	TokenDetailStats
	Errors        int   `json:"errors"`
	AvgDurationMS int64 `json:"avg_duration_ms"`
}

// UsageByHour holds usage stats per hour
type UsageByHour struct {
	Hour                  string  `json:"hour"`
	Requests              int     `json:"requests"`
	InTokens              int     `json:"in_tokens"`
	OutTokens             int     `json:"out_tokens"`
	CacheReadTokens       int     `json:"cache_read_tokens"`
	CacheCreationTokens   int     `json:"cache_creation_tokens"`
	CacheCreation5MTokens int     `json:"cache_creation_5m_tokens"`
	CacheCreation1HTokens int     `json:"cache_creation_1h_tokens"`
	CacheHitRate          float64 `json:"cache_hit_rate"`
	ReasoningTokens       int     `json:"reasoning_tokens"`
	TokenDetailStats
}

func cacheHitRate(read, input int) float64 {
	if input <= 0 || read <= 0 {
		return 0
	}
	return float64(read) / float64(input)
}

var reportMu sync.Mutex

// ReadAuditFile reads and parses the JSONL audit file
func ReadAuditFile(path string) ([]AuditEntry, error) {
	reportMu.Lock()
	defer reportMu.Unlock()

	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var entries []AuditEntry
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) // 1MB max line
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		var entry AuditEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue // skip invalid lines
		}
		entries = append(entries, entry)
	}
	return entries, scanner.Err()
}

// GenerateReport generates a usage report from audit entries
func GenerateReport(entries []AuditEntry) Report {
	report := Report{
		GeneratedAt:   time.Now(),
		TotalRequests: len(entries),
	}

	apiKeyStats := make(map[string]*UsageByAPIKey)
	modelStats := make(map[string]*UsageByModel)
	channelStats := make(map[string]*UsageByChannel)
	hourStats := make(map[string]*UsageByHour)
	apiKeyDur := make(map[string]int64)
	modelDur := make(map[string]int64)
	channelDur := make(map[string]int64)

	var totalDur, totalFirstToken int64
	var firstTokenCount int

	for _, e := range entries {
		report.TotalInTokens += e.InTokens
		report.TotalOutTokens += e.OutTokens
		report.TotalCacheReadTokens += e.CacheReadTokens
		report.TotalCacheCreationTokens += e.CacheCreationTokens
		report.TotalCacheCreation5MTokens += e.CacheCreation5MTokens
		report.TotalCacheCreation1HTokens += e.CacheCreation1HTokens
		report.TotalReasoningTokens += e.ReasoningTokens
		if e.ResponseCache == "hit" {
			report.ResponseCacheHits++
		}
		addTokenDetailStats(&report.TokenDetailStats, e)
		totalDur += e.Duration
		if e.StatusCode >= 400 {
			report.TotalErrors++
		}

		if e.FirstTokenMS > 0 {
			totalFirstToken += e.FirstTokenMS
			firstTokenCount++
		}

		// API key stats
		key := e.APIKeyName
		if key == "" {
			key = "(anonymous)"
		}
		if _, ok := apiKeyStats[key]; !ok {
			apiKeyStats[key] = &UsageByAPIKey{APIKey: key}
		}
		apiKeyStats[key].Requests++
		apiKeyStats[key].InTokens += e.InTokens
		apiKeyStats[key].OutTokens += e.OutTokens
		apiKeyStats[key].CacheReadTokens += e.CacheReadTokens
		apiKeyStats[key].CacheCreationTokens += e.CacheCreationTokens
		apiKeyStats[key].CacheCreation5MTokens += e.CacheCreation5MTokens
		apiKeyStats[key].CacheCreation1HTokens += e.CacheCreation1HTokens
		apiKeyStats[key].ReasoningTokens += e.ReasoningTokens
		addTokenDetailStats(&apiKeyStats[key].TokenDetailStats, e)
		apiKeyDur[key] += e.Duration
		if e.StatusCode >= 400 {
			apiKeyStats[key].Errors++
		}

		// Model stats
		if e.Model != "" {
			if _, ok := modelStats[e.Model]; !ok {
				modelStats[e.Model] = &UsageByModel{Model: e.Model}
			}
			modelStats[e.Model].Requests++
			modelStats[e.Model].InTokens += e.InTokens
			modelStats[e.Model].OutTokens += e.OutTokens
			modelStats[e.Model].CacheReadTokens += e.CacheReadTokens
			modelStats[e.Model].CacheCreationTokens += e.CacheCreationTokens
			modelStats[e.Model].CacheCreation5MTokens += e.CacheCreation5MTokens
			modelStats[e.Model].CacheCreation1HTokens += e.CacheCreation1HTokens
			modelStats[e.Model].ReasoningTokens += e.ReasoningTokens
			addTokenDetailStats(&modelStats[e.Model].TokenDetailStats, e)
			modelDur[e.Model] += e.Duration
			if e.StatusCode >= 400 {
				modelStats[e.Model].Errors++
			}
		}

		// Channel stats
		if e.ChannelName != "" {
			if _, ok := channelStats[e.ChannelName]; !ok {
				channelStats[e.ChannelName] = &UsageByChannel{Channel: e.ChannelName}
			}
			channelStats[e.ChannelName].Requests++
			channelStats[e.ChannelName].InTokens += e.InTokens
			channelStats[e.ChannelName].OutTokens += e.OutTokens
			channelStats[e.ChannelName].CacheReadTokens += e.CacheReadTokens
			channelStats[e.ChannelName].CacheCreationTokens += e.CacheCreationTokens
			channelStats[e.ChannelName].CacheCreation5MTokens += e.CacheCreation5MTokens
			channelStats[e.ChannelName].CacheCreation1HTokens += e.CacheCreation1HTokens
			channelStats[e.ChannelName].ReasoningTokens += e.ReasoningTokens
			addTokenDetailStats(&channelStats[e.ChannelName].TokenDetailStats, e)
			channelDur[e.ChannelName] += e.Duration
			if e.StatusCode >= 400 {
				channelStats[e.ChannelName].Errors++
			}
		}

		// Hour stats
		if e.Timestamp != "" {
			if t, err := time.Parse(time.RFC3339, e.Timestamp); err == nil {
				hour := t.Format("2006-01-02 15:00")
				if _, ok := hourStats[hour]; !ok {
					hourStats[hour] = &UsageByHour{Hour: hour}
				}
				hourStats[hour].Requests++
				hourStats[hour].InTokens += e.InTokens
				hourStats[hour].OutTokens += e.OutTokens
				hourStats[hour].CacheReadTokens += e.CacheReadTokens
				hourStats[hour].CacheCreationTokens += e.CacheCreationTokens
				hourStats[hour].CacheCreation5MTokens += e.CacheCreation5MTokens
				hourStats[hour].CacheCreation1HTokens += e.CacheCreation1HTokens
				hourStats[hour].ReasoningTokens += e.ReasoningTokens
				addTokenDetailStats(&hourStats[hour].TokenDetailStats, e)
			}
		}
	}

	if report.TotalRequests > 0 {
		report.AvgDurationMS = float64(totalDur) / float64(report.TotalRequests)
	}
	if firstTokenCount > 0 {
		report.AvgFirstTokenMS = float64(totalFirstToken) / float64(firstTokenCount)
	}

	report.CacheHitRate = cacheHitRate(report.TotalCacheReadTokens, report.TotalInTokens)

	// Calculate averages, hit rates per API key, model, and channel
	for key, s := range apiKeyStats {
		if s.Requests > 0 {
			s.AvgDurationMS = apiKeyDur[key] / int64(s.Requests)
		}
		s.CacheHitRate = cacheHitRate(s.CacheReadTokens, s.InTokens)
	}
	for model, s := range modelStats {
		if s.Requests > 0 {
			s.AvgDurationMS = modelDur[model] / int64(s.Requests)
		}
		s.CacheHitRate = cacheHitRate(s.CacheReadTokens, s.InTokens)
	}
	for ch, s := range channelStats {
		if s.Requests > 0 {
			s.AvgDurationMS = channelDur[ch] / int64(s.Requests)
		}
		s.CacheHitRate = cacheHitRate(s.CacheReadTokens, s.InTokens)
	}
	for hour, s := range hourStats {
		_ = hour
		s.CacheHitRate = cacheHitRate(s.CacheReadTokens, s.InTokens)
	}

	// Convert maps to slices and sort
	report.ByAPIKey = sortByKey(apiKeyStats)
	report.ByModel = sortByModel(modelStats)
	report.ByChannel = sortByChannel(channelStats)
	report.ByHour = sortByHour(hourStats)

	return report
}

// sortByKey sorts by key name
func sortByKey(m map[string]*UsageByAPIKey) []UsageByAPIKey {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	result := make([]UsageByAPIKey, 0, len(m))
	for _, k := range keys {
		result = append(result, *m[k])
	}
	return result
}

// sortByModel sorts by model name
func sortByModel(m map[string]*UsageByModel) []UsageByModel {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	result := make([]UsageByModel, 0, len(m))
	for _, k := range keys {
		result = append(result, *m[k])
	}
	return result
}

// sortByChannel sorts by channel name
func sortByChannel(m map[string]*UsageByChannel) []UsageByChannel {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	result := make([]UsageByChannel, 0, len(m))
	for _, k := range keys {
		result = append(result, *m[k])
	}
	return result
}

// sortByHour sorts by hour
func sortByHour(m map[string]*UsageByHour) []UsageByHour {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	result := make([]UsageByHour, 0, len(m))
	for _, k := range keys {
		result = append(result, *m[k])
	}
	return result
}

func reportBorder(widths ...int) string {
	parts := make([]string, len(widths))
	for i, w := range widths {
		parts[i] = strings.Repeat("-", w)
	}
	return strings.Join(parts, "-+-")
}

func formatModalityCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

// FormatReport generates a human-readable ASCII table report
func FormatReport(report Report) string {
	var b strings.Builder

	b.WriteString(fmt.Sprintf("=== Usage Report (generated at %s) ===\n", report.GeneratedAt.Format("2006-01-02 15:04:05")))
	b.WriteString(fmt.Sprintf("Total Requests: %d\n", report.TotalRequests))
	b.WriteString(fmt.Sprintf("Total Tokens: In=%d Out=%d CacheRead=%d CacheCreation=%d CacheCreation5m=%d CacheCreation1h=%d Reasoning=%d\n",
		report.TotalInTokens, report.TotalOutTokens,
		report.TotalCacheReadTokens, report.TotalCacheCreationTokens,
		report.TotalCacheCreation5MTokens, report.TotalCacheCreation1HTokens,
		report.TotalReasoningTokens))
	b.WriteString(fmt.Sprintf("Prompt Cache Hit Rate: %.2f%%\n", report.CacheHitRate*100))
	if report.ResponseCacheHits > 0 {
		b.WriteString(fmt.Sprintf("Response Cache Hits: %d\n", report.ResponseCacheHits))
	}
	if report.TokenDetailStats.hasData() {
		b.WriteString(fmt.Sprintf("Token Details: InputAudio=%d InputImage=%d InputText=%d OutputAudio=%d OutputText=%d AcceptedPrediction=%d RejectedPrediction=%d ToolUsePrompt=%d\n",
			report.InputAudioTokens, report.InputImageTokens, report.InputTextTokens,
			report.OutputAudioTokens, report.OutputTextTokens,
			report.AcceptedPredictionTokens, report.RejectedPredictionTokens, report.ToolUsePromptTokens))
		if len(report.CacheTokensByModality) > 0 {
			b.WriteString("Cache Tokens By Modality: " + formatModalityCounts(report.CacheTokensByModality) + "\n")
		}
		if len(report.ThoughtsTokensByModality) > 0 {
			b.WriteString("Thoughts Tokens By Modality: " + formatModalityCounts(report.ThoughtsTokensByModality) + "\n")
		}
	}
	b.WriteString(fmt.Sprintf("Errors: %d\n", report.TotalErrors))
	b.WriteString(fmt.Sprintf("Avg Duration: %.0fms\n", report.AvgDurationMS))
	if report.AvgFirstTokenMS > 0 {
		b.WriteString(fmt.Sprintf("Avg First Token: %.0fms\n", report.AvgFirstTokenMS))
	}
	b.WriteString("\n")

	// API Key stats
	if len(report.ByAPIKey) > 0 {
		b.WriteString("=== By API Key ===\n")
		b.WriteString(fmt.Sprintf("%-20s | %6s | %10s | %10s | %10s | %10s | %10s | %7s | %6s\n",
			"API Key", "Reqs", "In Tokens", "Out Tokens", "Cache Read", "Cache Write", "Reasoning", "Hit%", "Errors"))
		b.WriteString(reportBorder(20, 6, 10, 10, 10, 10, 10, 7, 6) + "\n")
		for _, s := range report.ByAPIKey {
			b.WriteString(fmt.Sprintf("%-20s | %6d | %10d | %10d | %10d | %10d | %10d | %6.1f%% | %6d\n",
				s.APIKey, s.Requests, s.InTokens, s.OutTokens, s.CacheReadTokens, s.CacheCreationTokens, s.ReasoningTokens, s.CacheHitRate*100, s.Errors))
		}
		b.WriteString("\n")
	}

	// Model stats
	if len(report.ByModel) > 0 {
		b.WriteString("=== By Model ===\n")
		b.WriteString(fmt.Sprintf("%-25s | %6s | %10s | %10s | %10s | %10s | %10s | %7s | %6s\n",
			"Model", "Reqs", "In Tokens", "Out Tokens", "Cache Read", "Cache Write", "Reasoning", "Hit%", "Errors"))
		b.WriteString(reportBorder(25, 6, 10, 10, 10, 10, 10, 7, 6) + "\n")
		for _, s := range report.ByModel {
			b.WriteString(fmt.Sprintf("%-25s | %6d | %10d | %10d | %10d | %10d | %10d | %6.1f%% | %6d\n",
				s.Model, s.Requests, s.InTokens, s.OutTokens, s.CacheReadTokens, s.CacheCreationTokens, s.ReasoningTokens, s.CacheHitRate*100, s.Errors))
		}
		b.WriteString("\n")
	}

	// Channel stats
	if len(report.ByChannel) > 0 {
		b.WriteString("=== By Channel ===\n")
		b.WriteString(fmt.Sprintf("%-15s | %6s | %10s | %10s | %10s | %10s | %10s | %7s | %6s\n",
			"Channel", "Reqs", "In Tokens", "Out Tokens", "Cache Read", "Cache Write", "Reasoning", "Hit%", "Errors"))
		b.WriteString(reportBorder(15, 6, 10, 10, 10, 10, 10, 7, 6) + "\n")
		for _, s := range report.ByChannel {
			b.WriteString(fmt.Sprintf("%-15s | %6d | %10d | %10d | %10d | %10d | %10d | %6.1f%% | %6d\n",
				s.Channel, s.Requests, s.InTokens, s.OutTokens, s.CacheReadTokens, s.CacheCreationTokens, s.ReasoningTokens, s.CacheHitRate*100, s.Errors))
		}
		b.WriteString("\n")
	}

	// Hourly stats
	if len(report.ByHour) > 0 {
		b.WriteString("=== By Hour ===\n")
		b.WriteString(fmt.Sprintf("%-16s | %6s | %10s | %10s | %10s | %10s | %10s | %7s\n",
			"Hour", "Reqs", "In Tokens", "Out Tokens", "Cache Read", "Cache Write", "Reasoning", "Hit%"))
		b.WriteString(reportBorder(16, 6, 10, 10, 10, 10, 10, 7) + "\n")
		for _, s := range report.ByHour {
			b.WriteString(fmt.Sprintf("%-16s | %6d | %10d | %10d | %10d | %10d | %10d | %6.1f%%\n",
				s.Hour, s.Requests, s.InTokens, s.OutTokens, s.CacheReadTokens, s.CacheCreationTokens, s.ReasoningTokens, s.CacheHitRate*100))
		}
		b.WriteString("\n")
	}

	return b.String()
}

// FormatReportJSON generates a JSON report
func FormatReportJSON(report Report) ([]byte, error) {
	return json.MarshalIndent(report, "", "  ")
}
