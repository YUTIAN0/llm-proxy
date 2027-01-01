package logger

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestGenerateReport_Simple(t *testing.T) {
	entries := []AuditEntry{
		{
			RequestID:    "req1",
			Timestamp:    time.Now().Format(time.RFC3339),
			APIKeyName:   "user1",
			ChannelName:  "minimax",
			Model:        "gpt-4o",
			InTokens:     100,
			OutTokens:    200,
			Duration:     500,
			FirstTokenMS: 100,
			IsStream:     true,
			StatusCode:   200,
		},
		{
			RequestID:    "req2",
			Timestamp:    time.Now().Format(time.RFC3339),
			APIKeyName:   "user1",
			ChannelName:  "minimax",
			Model:        "gpt-4o",
			InTokens:     150,
			OutTokens:    300,
			Duration:     600,
			FirstTokenMS: 120,
			IsStream:     true,
			StatusCode:   200,
		},
		{
			RequestID:   "req3",
			Timestamp:   time.Now().Format(time.RFC3339),
			APIKeyName:  "user2",
			ChannelName: "backup",
			Model:       "gpt-4o",
			InTokens:    200,
			OutTokens:   400,
			Duration:    700,
			IsStream:    false,
			StatusCode:  400,
		},
	}

	report := GenerateReport(entries)
	if report.TotalRequests != 3 {
		t.Errorf("expected 3 requests, got %d", report.TotalRequests)
	}
	if report.TotalInTokens != 450 {
		t.Errorf("expected 450 in tokens, got %d", report.TotalInTokens)
	}
	if report.TotalOutTokens != 900 {
		t.Errorf("expected 900 out tokens, got %d", report.TotalOutTokens)
	}
	if report.TotalErrors != 1 {
		t.Errorf("expected 1 error, got %d", report.TotalErrors)
	}
	if len(report.ByAPIKey) != 2 {
		t.Errorf("expected 2 api keys, got %d", len(report.ByAPIKey))
	}
	if len(report.ByModel) != 1 {
		t.Errorf("expected 1 model, got %d", len(report.ByModel))
	}
}

func TestGenerateReport_CacheAndReasoningTokens(t *testing.T) {
	ts := time.Now().Format(time.RFC3339)
	entries := []AuditEntry{
		{
			RequestID:                "req1",
			Timestamp:                ts,
			APIKeyName:               "user1",
			ChannelName:              "claude",
			Model:                    "claude-4",
			InTokens:                 160,
			OutTokens:                40,
			CacheReadTokens:          100,
			CacheCreationTokens:      50,
			CacheCreation5MTokens:    30,
			CacheCreation1HTokens:    20,
			ReasoningTokens:          12,
			InputAudioTokens:         5,
			InputImageTokens:         6,
			InputTextTokens:          149,
			OutputAudioTokens:        2,
			OutputTextTokens:         38,
			AcceptedPredictionTokens: 7,
			RejectedPredictionTokens: 3,
			ToolUsePromptTokens:      4,
			CacheTokensByModality:    map[string]int{"TEXT": 80, "IMAGE": 20},
			ThoughtsTokensByModality: map[string]int{"TEXT": 12},
			StatusCode:               200,
		},
		{
			RequestID:           "req2",
			Timestamp:           ts,
			APIKeyName:          "user1",
			ChannelName:         "claude",
			Model:               "claude-4",
			InTokens:            20,
			OutTokens:           5,
			CacheReadTokens:     10,
			CacheCreationTokens: 0,
			ReasoningTokens:     3,
			StatusCode:          200,
			ResponseCache:       "hit",
		},
	}

	report := GenerateReport(entries)
	if report.TotalCacheReadTokens != 110 || report.TotalCacheCreationTokens != 50 || report.TotalReasoningTokens != 15 ||
		report.TotalCacheCreation5MTokens != 30 || report.TotalCacheCreation1HTokens != 20 ||
		report.ResponseCacheHits != 1 || report.CacheHitRate != float64(110)/float64(180) {
		t.Errorf("unexpected totals: %+v", report)
	}
	if len(report.ByAPIKey) != 1 || report.ByAPIKey[0].CacheReadTokens != 110 ||
		report.ByAPIKey[0].CacheCreationTokens != 50 || report.ByAPIKey[0].ReasoningTokens != 15 ||
		report.ByAPIKey[0].CacheCreation5MTokens != 30 || report.ByAPIKey[0].CacheCreation1HTokens != 20 ||
		report.ByAPIKey[0].CacheHitRate != float64(110)/float64(180) {
		t.Errorf("unexpected by-api-key stats: %+v", report.ByAPIKey)
	}
	if len(report.ByModel) != 1 || report.ByModel[0].CacheReadTokens != 110 ||
		report.ByModel[0].CacheCreationTokens != 50 || report.ByModel[0].ReasoningTokens != 15 ||
		report.ByModel[0].CacheCreation5MTokens != 30 || report.ByModel[0].CacheCreation1HTokens != 20 ||
		report.ByModel[0].CacheHitRate != float64(110)/float64(180) {
		t.Errorf("unexpected by-model stats: %+v", report.ByModel)
	}
	if len(report.ByChannel) != 1 || report.ByChannel[0].CacheReadTokens != 110 ||
		report.ByChannel[0].CacheCreationTokens != 50 || report.ByChannel[0].ReasoningTokens != 15 ||
		report.ByChannel[0].CacheCreation5MTokens != 30 || report.ByChannel[0].CacheCreation1HTokens != 20 ||
		report.ByChannel[0].CacheHitRate != float64(110)/float64(180) {
		t.Errorf("unexpected by-channel stats: %+v", report.ByChannel)
	}
	if len(report.ByHour) != 1 || report.ByHour[0].CacheReadTokens != 110 ||
		report.ByHour[0].CacheCreationTokens != 50 || report.ByHour[0].ReasoningTokens != 15 ||
		report.ByHour[0].CacheCreation5MTokens != 30 || report.ByHour[0].CacheCreation1HTokens != 20 ||
		report.ByHour[0].CacheHitRate != float64(110)/float64(180) {
		t.Errorf("unexpected by-hour stats: %+v", report.ByHour)
	}
	if report.InputAudioTokens != 5 || report.InputImageTokens != 6 || report.InputTextTokens != 149 ||
		report.OutputAudioTokens != 2 || report.OutputTextTokens != 38 ||
		report.AcceptedPredictionTokens != 7 || report.RejectedPredictionTokens != 3 ||
		report.ToolUsePromptTokens != 4 || report.CacheTokensByModality["TEXT"] != 80 ||
		report.CacheTokensByModality["IMAGE"] != 20 || report.ThoughtsTokensByModality["TEXT"] != 12 {
		t.Errorf("unexpected fine-grained totals: %+v", report.TokenDetailStats)
	}
	if report.ByModel[0].InputAudioTokens != 5 || report.ByAPIKey[0].ToolUsePromptTokens != 4 ||
		report.ByChannel[0].OutputTextTokens != 38 || report.ByHour[0].CacheTokensByModality["TEXT"] != 80 {
		t.Errorf("unexpected fine-grained breakdown: %+v / %+v / %+v / %+v",
			report.ByAPIKey[0], report.ByModel[0], report.ByChannel[0], report.ByHour[0])
	}

	text := FormatReport(report)
	for _, want := range []string{
		"CacheRead=110", "CacheCreation=50", "CacheCreation5m=30", "CacheCreation1h=20", "Reasoning=15",
		"Cache Read", "Cache Write", "Reasoning", "Prompt Cache Hit Rate:", "Response Cache Hits: 1", "Hit%",
		"Token Details:", "InputAudio=5", "ToolUsePrompt=4", "Cache Tokens By Modality: IMAGE=20, TEXT=80",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("formatted report missing %q:\n%s", want, text)
		}
	}
}

func TestFormatReport(t *testing.T) {
	entries := []AuditEntry{
		{
			RequestID:   "req1",
			Timestamp:   time.Now().Format(time.RFC3339),
			APIKeyName:  "user1",
			ChannelName: "minimax",
			Model:       "gpt-4o",
			InTokens:    100,
			OutTokens:   200,
			Duration:    500,
			StatusCode:  200,
		},
	}
	report := GenerateReport(entries)
	text := FormatReport(report)
	if text == "" {
		t.Error("expected non-empty report")
	}
	if !strings.Contains(text, "Total Requests: 1") {
		t.Errorf("expected 'Total Requests: 1' in report, got:\n%s", text)
	}
}

func TestFormatReportJSON(t *testing.T) {
	entries := []AuditEntry{
		{
			RequestID:   "req1",
			Timestamp:   time.Now().Format(time.RFC3339),
			APIKeyName:  "user1",
			ChannelName: "minimax",
			Model:       "gpt-4o",
			InTokens:    100,
			OutTokens:   200,
			Duration:    500,
			StatusCode:  200,
		},
	}
	report := GenerateReport(entries)
	jsonBytes, err := FormatReportJSON(report)
	if err != nil {
		t.Fatalf("FormatReportJSON: %v", err)
	}
	if jsonBytes == nil {
		t.Fatal("expected non-empty JSON")
	}
	if !strings.Contains(string(jsonBytes), "total_requests") {
		t.Errorf("expected 'total_requests' in JSON, got:\n%s", string(jsonBytes))
	}
}

func TestReadAuditFile_NonExistent(t *testing.T) {
	_, err := ReadAuditFile("/nonexistent/file.jsonl")
	if err == nil {
		t.Error("expected error for non-existent file")
	}
}

func TestReadAuditFile_Empty(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "test-audit-empty-*.jsonl")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	tmpFile.Close()

	result, err := ReadAuditFile(tmpFile.Name())
	if err != nil {
		t.Fatalf("ReadAuditFile: %v", err)
	}
	if len(result) != 0 {
		t.Errorf("expected 0 entries, got %d", len(result))
	}
}

func TestGenerateReport_Empty(t *testing.T) {
	report := GenerateReport(nil)
	if report.TotalRequests != 0 {
		t.Errorf("expected 0 requests, got %d", report.TotalRequests)
	}
	if report.AvgDurationMS != 0 {
		t.Errorf("expected 0 avg duration, got %f", report.AvgDurationMS)
	}
}
