package channel

import (
	"errors"
	"testing"

	"github.com/llm-proxy/config"
)

func testLBChannels() []*config.ChannelConfig {
	return []*config.ChannelConfig{
		{Name: "a", Weight: 3, Priority: 1, Models: []string{"m"}},
		{Name: "b", Weight: 1, Priority: 1, Models: []string{"m"}},
		{Name: "c", Weight: 1, Priority: 0, Models: []string{"m"}},
	}
}

func names(chs []*config.ChannelConfig) []string {
	out := make([]string, len(chs))
	for i, ch := range chs {
		out[i] = ch.Name
	}
	return out
}

func TestOrderChannels_PriorityAndHighTierFirst(t *testing.T) {
	ordered := OrderChannels(testLBChannels(), "m", "priority")
	got := names(ordered)
	if got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("unexpected priority order: %v", got)
	}
}

func TestOrderChannels_WeightedDistribution(t *testing.T) {
	resetLoadBalancerState()
	counts := map[string]int{}
	base := []*config.ChannelConfig{
		{Name: "a", Weight: 3, Priority: 1},
		{Name: "b", Weight: 1, Priority: 1},
	}
	for i := 0; i < 8; i++ {
		ordered := OrderChannels(base, "m", "weighted")
		counts[ordered[0].Name]++
	}
	if counts["a"] != 6 || counts["b"] != 2 {
		t.Fatalf("expected weighted split 6/2, got %v", counts)
	}
}

func TestOrderChannels_RoundRobin(t *testing.T) {
	resetLoadBalancerState()
	counts := map[string]int{}
	base := []*config.ChannelConfig{{Name: "a"}, {Name: "b"}}
	for i := 0; i < 4; i++ {
		ordered := OrderChannels(base, "m", "round_robin")
		counts[ordered[0].Name]++
	}
	if counts["a"] != 2 || counts["b"] != 2 {
		t.Fatalf("expected round-robin split 2/2, got %v", counts)
	}
}

func TestOrderChannels_LeastConnections(t *testing.T) {
	base := []*config.ChannelConfig{{Name: "a"}, {Name: "b"}}
	if !TryAcquireChannel("a") || !TryAcquireChannel("a") {
		t.Fatal("failed to acquire channel a slots")
	}
	defer ReleaseChannel("a")
	defer ReleaseChannel("a")
	ordered := OrderChannels(base, "m", "least_connections")
	if ordered[0].Name != "b" {
		t.Fatalf("expected idle channel b first, got %s", ordered[0].Name)
	}
}

func TestChannelConcurrencyLimit(t *testing.T) {
	Init(&config.Config{Channels: []config.ChannelConfig{{Name: "limited", MaxConcurrent: 1}}})
	if !TryAcquireChannel("limited") {
		t.Fatal("first acquire should succeed")
	}
	if TryAcquireChannel("limited") {
		t.Fatal("second acquire should be rejected")
	}
	ReleaseChannel("limited")
	if !TryAcquireChannel("limited") {
		t.Fatal("acquire after release should succeed")
	}
	ReleaseChannel("limited")
}

func TestResolveChannelCandidates_AllMappedChannels(t *testing.T) {
	cfg := &config.Config{
		DefaultChannel: "def",
		Channels: []config.ChannelConfig{
			{Name: "a", Models: []string{"m"}},
			{Name: "b", Models: []string{"m"}},
			{Name: "def", Models: []string{"other"}},
		},
		APIKeys: []config.APIKeyConfig{{
			Key:  "k",
			Name: "user",
			Channels: map[string][]string{
				"m": {"b", "a"},
			},
		}},
	}
	Init(cfg)
	cands, ak, name := ResolveChannelCandidates("k", "m")
	if ak == nil || name != "user" {
		t.Fatalf("expected api key user, got ak=%v name=%q", ak, name)
	}
	got := names(cands)
	if len(got) != 2 || got[0] != "b" || got[1] != "a" {
		t.Fatalf("expected mapped channel order [b a], got %v", got)
	}
}

func TestAPIKeyRateLimits(t *testing.T) {
	ResetRateLimitState()
	t.Cleanup(ResetRateLimitState)
	ak := &config.APIKeyConfig{Name: "u", RPM: 2}
	if err := CheckAPIKeyLimits("k", ak); err != nil {
		t.Fatalf("request 1 rejected: %v", err)
	}
	if err := CheckAPIKeyLimits("k", ak); err != nil {
		t.Fatalf("request 2 rejected: %v", err)
	}
	err := CheckAPIKeyLimits("k", ak)
	var rlErr *RateLimitError
	if !errors.As(err, &rlErr) || rlErr.Scope != "rpm" || rlErr.RetryAfter <= 0 {
		t.Fatalf("expected rpm rate limit error, got %v", err)
	}
}

func TestRecordUsageCacheAndReasoningStats(t *testing.T) {
	InitStats(config.StatsConfig{Enabled: true})
	t.Cleanup(StopStats)

	RecordUsage("alice", "claude-4", UsageStats{
		InputTokens:              160,
		OutputTokens:             40,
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
	})
	RecordStats("alice", "claude-4", 20, 5)

	snap := StatsSnapshot()
	if snap == nil {
		t.Fatal("expected stats snapshot")
	}
	keys, _ := snap["keys"].([]map[string]any)
	if len(keys) != 1 {
		t.Fatalf("expected 1 key, got %v", snap["keys"])
	}
	key := keys[0]
	if key["name"] != "alice" || key["requests"] != int64(2) {
		t.Errorf("unexpected key stats: %v", key)
	}
	if key["input_tokens"] != int64(180) || key["output_tokens"] != int64(45) ||
		key["cache_read_tokens"] != int64(100) || key["cache_creation_tokens"] != int64(50) ||
		key["cache_creation_5m_tokens"] != int64(30) || key["cache_creation_1h_tokens"] != int64(20) ||
		key["cache_hit_rate"] != float64(100)/float64(180) ||
		key["reasoning_tokens"] != int64(12) {
		t.Errorf("unexpected token totals: %v", key)
	}
	models, _ := key["models"].(map[string]any)
	model, _ := models["claude-4"].(map[string]any)
	if model == nil {
		t.Fatalf("missing model stats: %v", models)
	}
	if model["input_tokens"] != int64(180) || model["output_tokens"] != int64(45) ||
		model["cache_read_tokens"] != int64(100) || model["cache_creation_tokens"] != int64(50) ||
		model["cache_creation_5m_tokens"] != int64(30) || model["cache_creation_1h_tokens"] != int64(20) ||
		model["cache_hit_rate"] != float64(100)/float64(180) ||
		model["reasoning_tokens"] != int64(12) {
		t.Errorf("unexpected model token totals: %v", model)
	}
	if model["input_audio_tokens"] != int64(5) || model["input_image_tokens"] != int64(6) ||
		model["input_text_tokens"] != int64(149) || model["output_audio_tokens"] != int64(2) ||
		model["output_text_tokens"] != int64(38) || model["accepted_prediction_tokens"] != int64(7) ||
		model["rejected_prediction_tokens"] != int64(3) || model["tool_use_prompt_tokens"] != int64(4) {
		t.Errorf("unexpected model fine-grained totals: %v", model)
	}
	cacheMods, _ := model["cache_tokens_by_modality"].(map[string]int64)
	if cacheMods["TEXT"] != int64(80) || cacheMods["IMAGE"] != int64(20) {
		t.Errorf("unexpected cache modality totals: %v", cacheMods)
	}
	thoughtMods, _ := model["thoughts_tokens_by_modality"].(map[string]int64)
	if thoughtMods["TEXT"] != int64(12) {
		t.Errorf("unexpected thoughts modality totals: %v", thoughtMods)
	}
}

func TestAPIKeyQuotaStatusBreakdown(t *testing.T) {
	ResetRateLimitState()
	t.Cleanup(ResetRateLimitState)
	RecordAPIKeyUsage("k", UsageStats{
		InputTokens:         60,
		OutputTokens:        10,
		CacheReadTokens:     30,
		CacheCreationTokens: 5,
		ReasoningTokens:     4,
	})
	status := APIKeyQuotaStatus("k", nil)
	want := map[string]int{
		"minute_tokens":                70,
		"day_tokens":                   70,
		"month_tokens":                 70,
		"minute_input_tokens":          60,
		"minute_output_tokens":         10,
		"minute_cache_read_tokens":     30,
		"minute_cache_creation_tokens": 5,
		"minute_reasoning_tokens":      4,
		"day_input_tokens":             60,
		"day_cache_read_tokens":        30,
		"month_output_tokens":          10,
		"month_cache_creation_tokens":  5,
		"month_reasoning_tokens":       4,
	}
	for k, v := range want {
		if status[k] != v {
			t.Errorf("status[%q] = %v, want %d (status=%v)", k, status[k], v, status)
		}
	}
}

func TestAPIKeyTokenQuotas(t *testing.T) {
	ResetRateLimitState()
	t.Cleanup(ResetRateLimitState)
	ak := &config.APIKeyConfig{Name: "u", TPM: 100, DailyTokenQuota: 1000, MonthlyTokenQuota: 5000}
	RecordAPIKeyTokenUsage("k", 60)
	if err := CheckAPIKeyLimits("k", ak); err != nil {
		t.Fatalf("under tpm should pass: %v", err)
	}
	RecordAPIKeyTokenUsage("k", 50)
	err := CheckAPIKeyLimits("k", ak)
	var rlErr *RateLimitError
	if !errors.As(err, &rlErr) || rlErr.Scope != "tpm" {
		t.Fatalf("expected tpm limit, got %v", err)
	}

	ResetRateLimitState()
	ak = &config.APIKeyConfig{Name: "u", DailyTokenQuota: 100}
	RecordAPIKeyTokenUsage("k2", 100)
	err = CheckAPIKeyLimits("k2", ak)
	if !errors.As(err, &rlErr) || rlErr.Scope != "daily_token_quota" {
		t.Fatalf("expected daily quota limit, got %v", err)
	}

	ResetRateLimitState()
	ak = &config.APIKeyConfig{Name: "u", MonthlyTokenQuota: 100}
	RecordAPIKeyTokenUsage("k3", 101)
	err = CheckAPIKeyLimits("k3", ak)
	if !errors.As(err, &rlErr) || rlErr.Scope != "monthly_token_quota" {
		t.Fatalf("expected monthly quota limit, got %v", err)
	}
}
