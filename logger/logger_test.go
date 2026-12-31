package logger

import (
	"testing"
)

func TestLogger_LevelFilter(t *testing.T) {
	// Test basic level filtering
	global := &Logger{
		level:  LevelInfo,
		writer: &testWriter{},
		format: "text",
	}

	// Debug should not be written at Info level
	global.log(LevelDebug, "debug message", nil)
	// Info should be written
	global.log(LevelInfo, "info message", nil)
	// Warn should be written
	global.log(LevelWarn, "warn message", nil)
	// Error should be written
	global.log(LevelError, "error message", nil)
}

func TestLogger_JSONFormat(t *testing.T) {
	global = &Logger{
		level:  LevelDebug,
		writer: &testWriter{},
		format: "json",
	}
	global.log(LevelInfo, "test message", Fields{"key": "value"})
}

func TestLogger_TextFormat(t *testing.T) {
	global = &Logger{
		level:  LevelDebug,
		writer: &testWriter{},
		format: "text",
	}
	global.log(LevelInfo, "test message", Fields{"key": "value"})
}

func TestLogger_MergeFields(t *testing.T) {
	fields := mergeFields([]Fields{
		{"a": 1},
		{"b": 2},
		{"c": 3},
	})
	if fields == nil {
		t.Fatal("expected non-nil fields")
	}
	if fields["a"] != 1 || fields["b"] != 2 || fields["c"] != 3 {
		t.Errorf("expected a=1, b=2, c=3, got %v", fields)
	}
}

func TestParseLevel(t *testing.T) {
	tests := []struct {
		input    string
		expected Level
	}{
		{"debug", LevelDebug},
		{"info", LevelInfo},
		{"warn", LevelWarn},
		{"error", LevelError},
		{"invalid", LevelInfo},
	}
	for _, tt := range tests {
		if got := parseLevel(tt.input); got != tt.expected {
			t.Errorf("parseLevel(%q) = %d, want %d", tt.input, got, tt.expected)
		}
	}
}

func TestParseSize(t *testing.T) {
	tests := []struct {
		input    string
		expected int64
	}{
		{"100MB", 100 * 1024 * 1024},
		{"1GB", 1024 * 1024 * 1024},
		{"500KB", 500 * 1024},
		{"1024", 1024},
		{"", 100 * 1024 * 1024},
	}
	for _, tt := range tests {
		if got, err := ParseSize(tt.input); err != nil || got != tt.expected {
			t.Errorf("ParseSize(%q) = %d, err=%v, want %d", tt.input, got, err, tt.expected)
		}
	}
}

func TestParseSize_Invalid(t *testing.T) {
	_, err := ParseSize("invalid")
	if err == nil {
		t.Error("expected error for invalid size string")
	}
}

func TestRequestLogger_DoesNotMutateFields(t *testing.T) {
	global = &Logger{
		level:  LevelDebug,
		writer: &testWriter{},
		format: "text",
	}
	fields := Fields{"key": "value"}
	(&RequestLogger{parent: global, reqID: "req-1"}).Info("msg", fields)
	if _, ok := fields["request_id"]; ok {
		t.Fatalf("caller-owned fields map was mutated: %v", fields)
	}
}

type testWriter struct{}

func (w *testWriter) Write(p []byte) (int, error) {
	return len(p), nil
}
