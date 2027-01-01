package channel

import (
	"sync"
	"testing"
	"time"

	"github.com/llm-proxy/config"
)

func TestChannelKeyPoolSnapshotAndZeroCooldown(t *testing.T) {
	cfg := &config.Config{
		DefaultChannel: "auth",
		Channels: []config.ChannelConfig{
			{
				Name: "auth", APIKey: "k1", APIKeys: []string{"k2", "k1"}, KeyCooldown: "0s",
				BaseURL: "http://example.invalid", Format: "openai", Models: []string{"m"},
			},
			{
				Name: "noauth", BaseURL: "http://example.invalid", Format: "openai", Models: []string{"n"},
			},
		},
	}
	Init(cfg)
	t.Cleanup(func() { Init(&config.Config{}) })

	snap := ChannelKeyPoolSnapshot()
	if got := snap["auth"]; got["keys"] != 2 || got["available"] != 2 || got["cooled"] != 0 {
		t.Fatalf("auth snapshot = %+v", got)
	}
	if got := snap["noauth"]; got["keys"] != 0 || got["available"] != 0 || got["cooled"] != 0 {
		t.Fatalf("noauth snapshot = %+v", got)
	}

	// key_cooldown: 0s disables cooldown instead of silently using 60s.
	MarkChannelKeyFailure("auth", "k1", 0)
	if got := ChannelKeyPoolSnapshot()["auth"]; got["cooled"] != 0 || got["available"] != 2 {
		t.Fatalf("zero cooldown still cooled key: %+v", got)
	}
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		key, _, ok := AcquireChannelKey("auth")
		if !ok {
			t.Fatal("expected available key")
		}
		seen[key] = true
	}
	if !seen["k1"] || !seen["k2"] {
		t.Fatalf("expected both keys selectable, saw %v", seen)
	}
}

func TestChannelKeyPoolConcurrentInitAndLookupNoDeadlock(t *testing.T) {
	cfg := &config.Config{
		DefaultChannel: "a",
		Channels: []config.ChannelConfig{{
			Name: "a", APIKey: "k1", BaseURL: "http://example.invalid", Format: "openai", Models: []string{"m"},
		}},
	}
	Init(cfg)
	t.Cleanup(func() { Init(&config.Config{}) })

	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			if i%2 == 0 {
				Init(cfg)
			} else {
				Init(&config.Config{})
			}
		}
		close(done)
	}()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				AcquireChannelKey("missing")
				AcquireChannelKey("a")
				MarkChannelKeyFailure("missing", "x", time.Millisecond)
				MarkChannelKeySuccess("a", "k1")
				ChannelKeyPoolSnapshot()
			}
		}()
	}

	select {
	case <-done:
		wg.Wait()
	case <-time.After(3 * time.Second):
		t.Fatal("key pool concurrent init/lookup deadlocked")
	}
}
