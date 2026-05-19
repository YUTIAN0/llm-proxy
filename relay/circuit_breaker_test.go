package relay

import (
	"sync"
	"testing"
	"time"
)

func TestCircuitBreaker_InitialStateIsClosed(t *testing.T) {
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 5,
		timeout:       30 * time.Second,
		halfOpenMax:   1,
	}
	if cb.State() != "closed" {
		t.Errorf("expected state 'closed', got %s", cb.State())
	}
	if !cb.Allow() {
		t.Error("expected Allow to return true in closed state")
	}
}

func TestCircuitBreaker_OpensAfterFailures(t *testing.T) {
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 3,
		timeout:       30 * time.Second,
		halfOpenMax:   1,
	}
	for i := 0; i < 3; i++ {
		cb.RecordFailure()
	}
	if cb.State() != "open" {
		t.Errorf("expected state 'open', got %s", cb.State())
	}
	if cb.Allow() {
		t.Error("expected Allow to return false in open state")
	}
}

func TestCircuitBreaker_TransitionsToHalfOpenAfterTimeout(t *testing.T) {
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 3,
		timeout:       50 * time.Millisecond,
		halfOpenMax:   1,
	}
	for i := 0; i < 3; i++ {
		cb.RecordFailure()
	}
	if cb.State() != "open" {
		t.Fatalf("expected state 'open', got %s", cb.State())
	}
	time.Sleep(60 * time.Millisecond)
	if cb.State() != "half-open" {
		t.Errorf("expected state 'half-open', got %s", cb.State())
	}
	if !cb.Allow() {
		t.Error("expected Allow to return true in half-open state")
	}
}

func TestCircuitBreaker_HalfOpenTransitionsToClosedOnSuccess(t *testing.T) {
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 2,
		timeout:       50 * time.Millisecond,
		halfOpenMax:   1,
	}
	cb.RecordFailure()
	cb.RecordFailure()
	cb.RecordFailure()
	time.Sleep(60 * time.Millisecond)
	cb.Allow()
	cb.RecordSuccess()
	if cb.State() != "closed" {
		t.Errorf("expected state 'closed' after success in half-open, got %s", cb.State())
	}
}

func TestCircuitBreaker_HalfOpenTransitionsToOpenOnFailure(t *testing.T) {
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 2,
		timeout:       50 * time.Millisecond,
		halfOpenMax:   1,
	}
	cb.RecordFailure()
	cb.RecordFailure()
	cb.RecordFailure()
	time.Sleep(60 * time.Millisecond)
	cb.Allow()
	cb.RecordFailure()
	if cb.State() != "open" {
		t.Errorf("expected state 'open' after failure in half-open, got %s", cb.State())
	}
}

func TestCircuitBreaker_Reset(t *testing.T) {
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 3,
		timeout:       30 * time.Second,
		halfOpenMax:   1,
	}
	for i := 0; i < 3; i++ {
		cb.RecordFailure()
	}
	if cb.State() != "open" {
		t.Fatalf("expected state 'open', got %s", cb.State())
	}
	cb.Reset()
	if cb.State() != "closed" {
		t.Errorf("expected state 'closed' after reset, got %s", cb.State())
	}
	if !cb.Allow() {
		t.Error("expected Allow to return true after reset")
	}
}

func TestCircuitBreaker_HalfOpenMax(t *testing.T) {
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 2,
		timeout:       50 * time.Millisecond,
		halfOpenMax:   2,
	}
	cb.RecordFailure()
	cb.RecordFailure()
	time.Sleep(60 * time.Millisecond)
	// Allow two requests in half-open
	if !cb.Allow() {
		t.Error("expected first half-open Allow")
	}
	if !cb.Allow() {
		t.Error("expected second half-open Allow")
	}
	// Third should be blocked
	if cb.Allow() {
		t.Error("expected third half-open Allow to return false")
	}
}

func TestCircuitBreaker_SuccessResetsFailCount(t *testing.T) {
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 3,
		timeout:       30 * time.Second,
		halfOpenMax:   1,
	}
	// Fail 2 times
	cb.RecordFailure()
	cb.RecordFailure()
	if cb.State() != "closed" {
		t.Error("expected still closed after 2 failures")
	}
	cb.RecordSuccess()
	cb.RecordFailure()
	cb.RecordFailure()
	if cb.State() != "closed" {
		t.Errorf("expected still closed after reset, got %s", cb.State())
	}
}

func TestCircuitBreaker_ConcurrentAccess(t *testing.T) {
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 100,
		timeout:       30 * time.Second,
		halfOpenMax:   1,
	}
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cb.Allow()
			cb.RecordSuccess()
		}()
	}
	wg.Wait()
}

func TestCircuitBreaker_IsOpen(t *testing.T) {
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 3,
		timeout:       50 * time.Millisecond,
		halfOpenMax:   1,
	}
	for i := 0; i < 3; i++ {
		cb.RecordFailure()
	}
	if !cb.IsOpen() {
		t.Error("expected IsOpen to return true")
	}
	time.Sleep(60 * time.Millisecond)
	if cb.IsOpen() {
		t.Error("expected IsOpen to return false after timeout")
	}
}

func TestParseModelThinkingSuffix(t *testing.T) {
	tests := []struct {
		model  string
		base   string
		level  string
	}{
		{"Qwen3-32B-thinking", "Qwen3-32B", "high"},
		{"Qwen3-32B-nothinking", "Qwen3-32B", "none"},
		{"gpt-4", "gpt-4", ""},
		{"claude-4", "claude-4", ""},
		{"", "", ""},
		{"my-model-thinking", "my-model", "high"},
	}
	for _, tt := range tests {
		base, level := parseModelThinkingSuffix(tt.model)
		if base != tt.base {
			t.Errorf("model %s: expected base %s, got %s", tt.model, tt.base, base)
		}
		if level != tt.level {
			t.Errorf("model %s: expected level %s, got %s", tt.model, tt.level, level)
		}
	}
}

func TestResponseToClaudeAdaptor_GetRequestURL(t *testing.T) {
	adaptor := &ResponsesToClaudeAdaptor{}
	tests := []struct {
		baseURL string
		want    string
	}{
		{"https://api.anthropic.com", "https://api.anthropic.com/v1/messages"},
		{"https://api.anthropic.com/v1", "https://api.anthropic.com/v1/messages"},
	}
	for _, tt := range tests {
		info := &RelayInfo{BaseURL: tt.baseURL, ThinkingLevel: ""}
		got, err := adaptor.GetRequestURL(info)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != tt.want {
			t.Errorf("baseURL %s: expected %s, got %s", tt.baseURL, tt.want, got)
		}
	}
}

func TestResponseToClaudeAdaptor_GetChannelName(t *testing.T) {
	adaptor := &ResponsesToClaudeAdaptor{}
	if adaptor.GetChannelName() != "openai-responses-to-claude" {
		t.Errorf("expected channel name 'openai-responses-to-claude', got %s", adaptor.GetChannelName())
	}
}