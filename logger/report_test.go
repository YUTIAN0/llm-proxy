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
			RequestID:  "req3",
			Timestamp:  time.Now().Format(time.RFC3339),
			APIKeyName: "user2",
			ChannelName: "backup",
			Model:      "gpt-4o",
			InTokens:   200,
			OutTokens:  400,
			Duration:   700,
			IsStream:   false,
			StatusCode: 400,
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

func TestFormatReport(t *testing.T) {
	entries := []AuditEntry{
		{
			RequestID:  "req1",
			Timestamp:  time.Now().Format(time.RFC3339),
			APIKeyName: "user1",
			ChannelName: "minimax",
			Model:      "gpt-4o",
			InTokens:   100,
			OutTokens:  200,
			Duration:   500,
			StatusCode: 200,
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
			RequestID:  "req1",
			Timestamp:  time.Now().Format(time.RFC3339),
			APIKeyName: "user1",
			ChannelName: "minimax",
			Model:      "gpt-4o",
			InTokens:   100,
			OutTokens:  200,
			Duration:   500,
			StatusCode: 200,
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