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
