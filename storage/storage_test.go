package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/llm-proxy/logger"
)

func openTestSQLite(t *testing.T) (*sqlStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nested", "proxy.db")
	store, err := Open(Options{Driver: "sqlite", DSN: path})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	})
	ss := store.(*sqlStore)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return ss, path
}

func TestOpenValidationAndSQLiteOptions(t *testing.T) {
	if _, err := Open(Options{}); err == nil {
		t.Fatal("expected error for empty driver")
	}
	if _, err := Open(Options{Driver: "sqlite"}); err == nil {
		t.Fatal("expected error for empty dsn")
	}
	if _, err := Open(Options{Driver: "mysql", DSN: "x"}); err == nil {
		t.Fatal("expected error for unsupported driver")
	}

	ss, _ := openTestSQLite(t)
	var journal string
	if err := ss.db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if journal != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journal)
	}
	var foreignKeys int
	if err := ss.db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}
}

func TestOpenSQLiteMemory(t *testing.T) {
	store, err := Open(Options{Driver: "sqlite", DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open memory sqlite: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate memory sqlite: %v", err)
	}
	entry := sampleEntry("mem-1", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err := store.InsertAudits(ctx, []logger.AuditEntry{entry}); err != nil {
		t.Fatalf("insert memory audit: %v", err)
	}
	entries, total, err := store.QueryAudits(ctx, AuditFilter{})
	if err != nil || total != 1 || len(entries) != 1 || entries[0].RequestID != "mem-1" {
		t.Fatalf("unexpected memory query: total=%d entries=%+v err=%v", total, entries, err)
	}
}

func TestOpenSQLiteFileURI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested-uri", "proxy.db")
	store, err := Open(Options{Driver: "sqlite", DSN: "file:" + path})
	if err != nil {
		t.Fatalf("open sqlite file uri: %v", err)
	}
	defer store.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("sqlite file not created at %s: %v", path, err)
	}
	ctx := context.Background()
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate file uri sqlite: %v", err)
	}
	entry := sampleEntry("uri-1", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err := store.InsertAudits(ctx, []logger.AuditEntry{entry}); err != nil {
		t.Fatalf("insert uri audit: %v", err)
	}
	_, total, err := store.QueryAudits(ctx, AuditFilter{APIKeyName: "alice"})
	if err != nil || total != 1 {
		t.Fatalf("query file uri sqlite: total=%d err=%v", total, err)
	}
}

func TestSQLitePlaceholderRebindForPostgres(t *testing.T) {
	s := &sqlStore{isPG: true}
	got := s.q("SELECT a FROM t WHERE a = ? AND b = ?")
	want := "SELECT a FROM t WHERE a = $1 AND b = $2"
	if got != want {
		t.Fatalf("q() = %q, want %q", got, want)
	}
	sqlite := &sqlStore{}
	if got := sqlite.q("SELECT a FROM t WHERE a = ?"); got != "SELECT a FROM t WHERE a = ?" {
		t.Fatalf("sqlite q() changed query: %q", got)
	}
}

func TestMigrateIdempotent(t *testing.T) {
	ss, _ := openTestSQLite(t)
	ctx := context.Background()
	if err := ss.Migrate(ctx); err != nil {
		t.Fatalf("second migrate failed: %v", err)
	}
	var versions int
	if err := ss.db.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&versions); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if versions != len(migrations) {
		t.Fatalf("migration rows = %d, want %d", versions, len(migrations))
	}
	var current int
	if err := ss.db.QueryRow("SELECT MAX(version) FROM schema_migrations").Scan(&current); err != nil {
		t.Fatalf("max version: %v", err)
	}
	if current != migrations[len(migrations)-1].version {
		t.Fatalf("schema version = %d, want %d", current, migrations[len(migrations)-1].version)
	}
}

func TestMigrateFromV1AddsResponseCacheColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatalf("open legacy sqlite: %v", err)
	}
	if _, err := raw.Exec(schemaMigrationsDDL); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for _, stmt := range migrations[0].statements {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("apply v1 migration: %v", err)
		}
	}
	if _, err := raw.Exec("INSERT INTO schema_migrations (version, applied_at_ms) VALUES (1, 1)"); err != nil {
		t.Fatalf("record v1: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close legacy sqlite: %v", err)
	}

	store, err := Open(Options{Driver: "sqlite", DSN: path})
	if err != nil {
		t.Fatalf("open legacy store: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate v1 to latest: %v", err)
	}
	entry := sampleEntry("legacy-1", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err := store.InsertAudits(ctx, []logger.AuditEntry{entry}); err != nil {
		t.Fatalf("insert audit after migration: %v", err)
	}
	entries, total, err := store.QueryAudits(ctx, AuditFilter{})
	if err != nil || total != 1 || len(entries) != 1 || entries[0].ResponseCache != "hit" {
		t.Fatalf("query migrated audit: total=%d entries=%+v err=%v", total, entries, err)
	}
}

func sampleEntry(id string, ts time.Time) logger.AuditEntry {
	return logger.AuditEntry{
		RequestID:                id,
		Timestamp:                ts.Format(time.RFC3339),
		Endpoint:                 "/v1/chat/completions",
		Method:                   "POST",
		Format:                   "openai",
		UpstreamFormat:           "openai",
		ClientIP:                 "127.0.0.1",
		UserAgent:                "test-agent",
		APIKeyName:               "alice",
		ChannelName:              "c1",
		Model:                    "m1",
		UpstreamModel:            "m1-up",
		InTokens:                 11,
		OutTokens:                7,
		TotalTokens:              18,
		CacheReadTokens:          3,
		CacheCreationTokens:      2,
		CacheCreation5MTokens:    1,
		CacheCreation1HTokens:    1,
		ReasoningTokens:          4,
		InputAudioTokens:         5,
		InputImageTokens:         6,
		InputTextTokens:          7,
		OutputAudioTokens:        8,
		OutputTextTokens:         9,
		AcceptedPredictionTokens: 10,
		RejectedPredictionTokens: 11,
		ToolUsePromptTokens:      12,
		CacheTokensByModality:    map[string]int{"TEXT": 3, "IMAGE": 1},
		ThoughtsTokensByModality: map[string]int{"TEXT": 4},
		RetryCount:               1,
		AttemptedChannels:        []string{"c1", "c1"},
		UpstreamDurationMS:       120,
		QueueDurationMS:          5,
		UpstreamErrorType:        "api_error",
		UpstreamErrorCode:        "overloaded",
		Duration:                 150,
		FirstTokenMS:             40,
		IsStream:                 true,
		StatusCode:               200,
		ResponseCache:            "hit",
	}
}

func TestInsertAndQueryAudits(t *testing.T) {
	ss, _ := openTestSQLite(t)
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

	a := sampleEntry("req-a", base)
	b := sampleEntry("req-b", base.Add(time.Minute))
	b.Endpoint = "/v1/messages"
	b.ChannelName = "c2"
	b.Model = "m2"
	b.APIKeyName = "bob"
	b.Format = "claude"
	b.UpstreamFormat = "openai"
	b.IsStream = false
	b.StatusCode = 429
	b.Error = "rate limited"
	b.AttemptedChannels = nil
	b.CacheTokensByModality = nil
	b.ThoughtsTokensByModality = nil

	c := sampleEntry("req-c", base.Add(2*time.Minute))
	c.Endpoint = "/v1/responses"
	c.StatusCode = 500
	c.Error = "boom"

	d := sampleEntry("req-d", base.Add(3*time.Minute))
	d.Endpoint = "/v1/responses/compact"
	d.StatusCode = 400
	d.Error = "bad"

	e := sampleEntry("req-e", base.Add(4*time.Minute))
	e.Endpoint = "/v1beta/models/gemini:generateContent"
	e.Format = "gemini"
	e.UpstreamFormat = "gemini"
	e.ChannelName = "c2"
	e.Model = "m2"
	e.APIKeyName = "bob"
	e.StatusCode = 200

	duplicate := sampleEntry("req-a", base.Add(10*time.Minute))
	duplicate.Model = "changed"
	empty := sampleEntry("", base)
	if err := ss.InsertAudits(ctx, []logger.AuditEntry{a, b, c, d, e, duplicate, empty}); err != nil {
		t.Fatalf("insert audits: %v", err)
	}

	all, total, err := ss.QueryAudits(ctx, AuditFilter{})
	if err != nil {
		t.Fatalf("query all: %v", err)
	}
	if total != 5 || len(all) != 5 {
		t.Fatalf("got total=%d len=%d, want 5", total, len(all))
	}
	if all[0].RequestID != "req-a" || all[4].RequestID != "req-e" {
		t.Fatalf("unexpected ascending order: %v .. %v", all[0].RequestID, all[4].RequestID)
	}
	got := all[0]
	if got.Model != "m1" {
		t.Fatalf("duplicate insert overwrote row: model=%q", got.Model)
	}
	if got.Timestamp != a.Timestamp || got.Endpoint != a.Endpoint || got.Method != a.Method ||
		got.Format != a.Format || got.UpstreamFormat != a.UpstreamFormat ||
		got.ClientIP != a.ClientIP || got.UserAgent != a.UserAgent ||
		got.APIKeyName != a.APIKeyName || got.ChannelName != a.ChannelName ||
		got.Model != a.Model || got.UpstreamModel != a.UpstreamModel ||
		got.InTokens != a.InTokens || got.OutTokens != a.OutTokens || got.TotalTokens != a.TotalTokens ||
		got.CacheReadTokens != a.CacheReadTokens || got.CacheCreationTokens != a.CacheCreationTokens ||
		got.CacheCreation5MTokens != a.CacheCreation5MTokens || got.CacheCreation1HTokens != a.CacheCreation1HTokens ||
		got.ReasoningTokens != a.ReasoningTokens || got.InputAudioTokens != a.InputAudioTokens ||
		got.InputImageTokens != a.InputImageTokens || got.InputTextTokens != a.InputTextTokens ||
		got.OutputAudioTokens != a.OutputAudioTokens || got.OutputTextTokens != a.OutputTextTokens ||
		got.AcceptedPredictionTokens != a.AcceptedPredictionTokens || got.RejectedPredictionTokens != a.RejectedPredictionTokens ||
		got.ToolUsePromptTokens != a.ToolUsePromptTokens || got.RetryCount != a.RetryCount ||
		got.UpstreamDurationMS != a.UpstreamDurationMS || got.QueueDurationMS != a.QueueDurationMS ||
		got.UpstreamErrorType != a.UpstreamErrorType || got.UpstreamErrorCode != a.UpstreamErrorCode ||
		got.Duration != a.Duration || got.FirstTokenMS != a.FirstTokenMS ||
		got.IsStream != a.IsStream || got.StatusCode != a.StatusCode || got.Error != a.Error {
		t.Fatalf("scanned entry mismatch:\ngot:  %+v\nwant: %+v", got, a)
	}
	if len(got.AttemptedChannels) != 2 || got.AttemptedChannels[0] != "c1" || got.AttemptedChannels[1] != "c1" {
		t.Fatalf("attempted channels mismatch: %v", got.AttemptedChannels)
	}
	if got.CacheTokensByModality["TEXT"] != 3 || got.CacheTokensByModality["IMAGE"] != 1 {
		t.Fatalf("cache modality mismatch: %v", got.CacheTokensByModality)
	}
	if got.ThoughtsTokensByModality["TEXT"] != 4 {
		t.Fatalf("thoughts modality mismatch: %v", got.ThoughtsTokensByModality)
	}
	if all[1].UpstreamFormat != "openai" || all[1].IsStream || all[1].Error != "rate limited" {
		t.Fatalf("scanned second entry mismatch: %+v", all[1])
	}
	if all[1].AttemptedChannels != nil || all[1].CacheTokensByModality != nil {
		t.Fatalf("nil slices/maps should round-trip as nil: %+v", all[1])
	}

	desc, _, err := ss.QueryAudits(ctx, AuditFilter{OrderDesc: true})
	if err != nil {
		t.Fatalf("query desc: %v", err)
	}
	if desc[0].RequestID != "req-e" || desc[4].RequestID != "req-a" {
		t.Fatalf("unexpected descending order: %v .. %v", desc[0].RequestID, desc[4].RequestID)
	}

	since := base.Add(2 * time.Minute)
	filterCases := []struct {
		name   string
		filter AuditFilter
		ids    []string
		total  int
	}{
		{"since", AuditFilter{Since: &since}, []string{"req-c", "req-d", "req-e"}, 3},
		{"min status default errors", AuditFilter{MinStatus: 400}, []string{"req-b", "req-c", "req-d"}, 3},
		{"min status 500", AuditFilter{MinStatus: 500}, []string{"req-c"}, 1},
		{"channel", AuditFilter{Channel: "c1"}, []string{"req-a", "req-c", "req-d"}, 3},
		{"model", AuditFilter{Model: "m1"}, []string{"req-a", "req-c", "req-d"}, 3},
		{"api key", AuditFilter{APIKeyName: "bob"}, []string{"req-b", "req-e"}, 2},
		{"format matches upstream too", AuditFilter{Format: "openai"}, []string{"req-a", "req-b", "req-c", "req-d"}, 4},
		{"format claude", AuditFilter{Format: "claude"}, []string{"req-b"}, 1},
		{"endpoint messages", AuditFilter{Endpoint: "/v1/messages"}, []string{"req-b"}, 1},
		{"endpoint responses excludes compact", AuditFilter{Endpoint: "/v1/responses"}, []string{"req-c"}, 1},
		{"endpoint compact", AuditFilter{Endpoint: "/v1/responses/compact"}, []string{"req-d"}, 1},
		{"endpoint gemini label", AuditFilter{Endpoint: "/v1beta/generateContent"}, []string{"req-e"}, 1},
		{"endpoint exact", AuditFilter{Endpoint: "/v1beta/models/gemini:generateContent"}, []string{"req-e"}, 1},
		{"endpoint chat", AuditFilter{Endpoint: "/v1/chat/completions"}, []string{"req-a"}, 1},
		{"limit offset", AuditFilter{Limit: 2, Offset: 1}, []string{"req-b", "req-c"}, 5},
		{"offset only", AuditFilter{Offset: 4}, []string{"req-e"}, 5},
		{"offset past end", AuditFilter{Limit: 2, Offset: 10}, nil, 5},
		{"combined", AuditFilter{Channel: "c1", MinStatus: 400, OrderDesc: true, Limit: 1}, []string{"req-d"}, 2},
	}
	for _, tc := range filterCases {
		entries, total, err := ss.QueryAudits(ctx, tc.filter)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if total != tc.total || len(entries) != len(tc.ids) {
			t.Fatalf("%s: total=%d len=%d, want total=%d len=%d", tc.name, total, len(entries), tc.total, len(tc.ids))
		}
		for i, id := range tc.ids {
			if entries[i].RequestID != id {
				t.Fatalf("%s: entries[%d]=%q, want %q", tc.name, i, entries[i].RequestID, id)
			}
		}
	}
}

func TestAuditTimestampFallback(t *testing.T) {
	fixed := time.Date(2026, 2, 3, 4, 5, 6, 123000000, time.UTC)
	if ms, raw := auditTimestamp(logger.AuditEntry{Timestamp: fixed.Format(time.RFC3339Nano)}); ms != fixed.UnixMilli() || raw == "" {
		t.Fatalf("unexpected parsed timestamp: ms=%d raw=%q", ms, raw)
	}
	if _, raw := auditTimestamp(logger.AuditEntry{}); raw == "" {
		t.Fatal("empty timestamp should be filled")
	}
	if _, raw := auditTimestamp(logger.AuditEntry{Timestamp: "not-a-time"}); raw != "not-a-time" {
		t.Fatalf("invalid timestamp raw = %q, want preserved", raw)
	}
}

func TestStatsSnapshot(t *testing.T) {
	ss, _ := openTestSQLite(t)
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

	e1 := sampleEntry("s1", base)
	e1.APIKeyName = "alice"
	e1.Model = "m1"
	e1.InTokens, e1.OutTokens = 10, 5
	e1.CacheReadTokens, e1.CacheCreationTokens, e1.ReasoningTokens = 3, 2, 1
	e1.InputAudioTokens, e1.InputImageTokens, e1.InputTextTokens = 1, 2, 3
	e1.OutputAudioTokens, e1.OutputTextTokens = 4, 5
	e1.AcceptedPredictionTokens, e1.RejectedPredictionTokens, e1.ToolUsePromptTokens = 6, 7, 8
	e1.CacheTokensByModality = map[string]int{"TEXT": 10}
	e1.ThoughtsTokensByModality = map[string]int{"TEXT": 1}

	e2 := sampleEntry("s2", base.Add(time.Minute))
	zeroExtras := func(e *logger.AuditEntry) {
		e.CacheReadTokens, e.CacheCreationTokens, e.CacheCreation5MTokens, e.CacheCreation1HTokens, e.ReasoningTokens = 0, 0, 0, 0, 0
		e.InputAudioTokens, e.InputImageTokens, e.InputTextTokens = 0, 0, 0
		e.OutputAudioTokens, e.OutputTextTokens = 0, 0
		e.AcceptedPredictionTokens, e.RejectedPredictionTokens, e.ToolUsePromptTokens = 0, 0, 0
		e.CacheTokensByModality = nil
		e.ThoughtsTokensByModality = nil
	}
	zeroExtras(&e2)
	e2.APIKeyName = "alice"
	e2.Model = "m1"
	e2.InTokens, e2.OutTokens = 5, 5

	e3 := sampleEntry("s3", base.Add(2*time.Minute))
	zeroExtras(&e3)
	e3.APIKeyName = "alice"
	e3.Model = "m2"
	e3.InTokens, e3.OutTokens = 7, 2

	e4 := sampleEntry("s4", base.Add(3*time.Minute))
	zeroExtras(&e4)
	e4.APIKeyName = ""
	e4.Model = ""
	e4.InTokens, e4.OutTokens = 1, 1

	e5 := sampleEntry("s5", base.Add(4*time.Minute))
	zeroExtras(&e5)
	e5.APIKeyName = "bob"
	e5.Model = "m1"
	e5.InTokens, e5.OutTokens = 4, 2
	e5.CacheTokensByModality = map[string]int{"IMAGE": 5}

	if err := ss.InsertAudits(ctx, []logger.AuditEntry{e1, e2, e3, e4, e5}); err != nil {
		t.Fatalf("insert audits: %v", err)
	}
	snap, err := ss.StatsSnapshot(ctx, 42)
	if err != nil {
		t.Fatalf("stats snapshot: %v", err)
	}
	if snap["uptime_seconds"] != int64(42) {
		t.Fatalf("uptime_seconds = %v, want 42", snap["uptime_seconds"])
	}
	keys, ok := snap["keys"].([]map[string]any)
	if !ok || len(keys) != 3 {
		t.Fatalf("unexpected keys: %#v", snap["keys"])
	}
	if keys[0]["name"] != "(anonymous)" || keys[1]["name"] != "alice" || keys[2]["name"] != "bob" {
		t.Fatalf("unexpected key ordering: %v, %v, %v", keys[0]["name"], keys[1]["name"], keys[2]["name"])
	}
	if keys[0]["requests"] != int64(1) || keys[0]["input_tokens"] != int64(1) {
		t.Fatalf("unexpected anonymous stats: %v", keys[0])
	}
	alice := keys[1]
	if alice["requests"] != int64(3) || alice["input_tokens"] != int64(22) || alice["output_tokens"] != int64(12) ||
		alice["cache_read_tokens"] != int64(3) || alice["cache_creation_tokens"] != int64(2) ||
		alice["cache_creation_5m_tokens"] != int64(1) || alice["cache_creation_1h_tokens"] != int64(1) ||
		alice["cache_hit_rate"] != float64(3)/float64(22) ||
		alice["reasoning_tokens"] != int64(1) || alice["input_audio_tokens"] != int64(1) ||
		alice["input_image_tokens"] != int64(2) || alice["input_text_tokens"] != int64(3) ||
		alice["output_audio_tokens"] != int64(4) || alice["output_text_tokens"] != int64(5) ||
		alice["accepted_prediction_tokens"] != int64(6) || alice["rejected_prediction_tokens"] != int64(7) ||
		alice["tool_use_prompt_tokens"] != int64(8) {
		t.Fatalf("unexpected alice totals: %v", alice)
	}
	cacheMods, _ := alice["cache_tokens_by_modality"].(map[string]int64)
	thoughtMods, _ := alice["thoughts_tokens_by_modality"].(map[string]int64)
	if cacheMods["TEXT"] != 10 || thoughtMods["TEXT"] != 1 {
		t.Fatalf("unexpected alice modality totals: cache=%v thoughts=%v", cacheMods, thoughtMods)
	}
	models, _ := alice["models"].(map[string]any)
	m1, _ := models["m1"].(map[string]any)
	m2, _ := models["m2"].(map[string]any)
	if m1 == nil || m2 == nil {
		t.Fatalf("missing model stats: %v", models)
	}
	if m1["requests"] != int64(2) || m1["input_tokens"] != int64(15) || m1["output_tokens"] != int64(10) ||
		m1["cache_read_tokens"] != int64(3) {
		t.Fatalf("unexpected m1 stats: %v", m1)
	}
	if m2["requests"] != int64(1) || m2["input_tokens"] != int64(7) || m2["output_tokens"] != int64(2) {
		t.Fatalf("unexpected m2 stats: %v", m2)
	}
	bob := keys[2]
	if bob["requests"] != int64(1) || bob["input_tokens"] != int64(4) || bob["output_tokens"] != int64(2) {
		t.Fatalf("unexpected bob stats: %v", bob)
	}
}

func TestImportAuditFile(t *testing.T) {
	ss, _ := openTestSQLite(t)
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	e1 := sampleEntry("imp-1", base)
	e2 := sampleEntry("imp-2", base.Add(time.Minute))
	e3 := sampleEntry("imp-3", base.Add(2*time.Minute))
	dup := sampleEntry("imp-1", base.Add(3*time.Minute))
	dup.Model = "overwritten"
	empty := sampleEntry("", base)
	lines := make([]string, 0, 7)
	appendJSON := func(v logger.AuditEntry) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		lines = append(lines, string(b))
	}
	appendJSON(e1)
	lines = append(lines, "   ")
	lines = append(lines, "{not-json")
	appendJSON(e2)
	appendJSON(dup)
	appendJSON(empty)
	appendJSON(e3)
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write audit jsonl: %v", err)
	}

	imported, err := ImportAuditFile(ctx, ss, path, 2)
	if err != nil {
		t.Fatalf("import audit file: %v", err)
	}
	if imported != 4 {
		t.Fatalf("imported = %d, want 4 valid entries", imported)
	}
	entries, total, err := ss.QueryAudits(ctx, AuditFilter{})
	if err != nil {
		t.Fatalf("query imported: %v", err)
	}
	if total != 3 || len(entries) != 3 {
		t.Fatalf("imported rows total=%d len=%d, want 3", total, len(entries))
	}
	for i, id := range []string{"imp-1", "imp-2", "imp-3"} {
		if entries[i].RequestID != id {
			t.Fatalf("entries[%d]=%q, want %q", i, entries[i].RequestID, id)
		}
	}
	if entries[0].Model != "m1" {
		t.Fatalf("duplicate import overwrote row: model=%q", entries[0].Model)
	}

	// Re-importing the same file is idempotent.
	imported, err = ImportAuditFile(ctx, ss, path, 1)
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if imported != 4 {
		t.Fatalf("second imported = %d, want 4", imported)
	}
	if _, total, err = ss.QueryAudits(ctx, AuditFilter{}); err != nil || total != 3 {
		t.Fatalf("rows after second import: total=%d err=%v", total, err)
	}

	if _, err := ImportAuditFile(ctx, nil, path, 0); err == nil {
		t.Fatal("expected error for nil store")
	}
	if _, err := ImportAuditFile(ctx, ss, "", 0); err == nil {
		t.Fatal("expected error for empty path")
	}
	if _, err := ImportAuditFile(ctx, ss, filepath.Join(t.TempDir(), "missing.jsonl"), 0); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestPrune(t *testing.T) {
	ss, _ := openTestSQLite(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	oldEntry := sampleEntry("old", now.AddDate(0, 0, -40))
	newEntry := sampleEntry("new", now.Add(-24*time.Hour))
	if err := ss.InsertAudits(ctx, []logger.AuditEntry{oldEntry, newEntry}); err != nil {
		t.Fatalf("insert audits: %v", err)
	}
	insertQuota := func(typ, key string, updated time.Time) {
		t.Helper()
		if _, err := ss.db.ExecContext(ctx,
			"INSERT INTO api_key_quota_usage (api_key_hash, period_type, period_key, updated_at_ms) VALUES (?, ?, ?, ?)",
			hashAPIKey(key), typ, typ+":"+key, updated.UnixMilli()); err != nil {
			t.Fatalf("insert quota row: %v", err)
		}
	}
	insertQuota("minute", "stale", now.Add(-25*time.Hour))
	insertQuota("day", "stale", now.AddDate(0, 0, -63))
	insertQuota("month", "stale", now.AddDate(-1, 0, -1))
	insertQuota("minute", "fresh", now.Add(-time.Hour))
	insertQuota("day", "fresh", now.Add(-24*time.Hour))
	insertQuota("month", "fresh", now.Add(-24*time.Hour))

	if err := ss.Prune(ctx, now, 30); err != nil {
		t.Fatalf("prune: %v", err)
	}
	entries, total, err := ss.QueryAudits(ctx, AuditFilter{})
	if err != nil {
		t.Fatalf("query after prune: %v", err)
	}
	if total != 1 || len(entries) != 1 || entries[0].RequestID != "new" {
		t.Fatalf("unexpected audits after prune: total=%d entries=%+v", total, entries)
	}
	var remaining int
	if err := ss.db.QueryRow("SELECT COUNT(*) FROM api_key_quota_usage").Scan(&remaining); err != nil {
		t.Fatalf("count quota rows: %v", err)
	}
	if remaining != 3 {
		t.Fatalf("remaining quota rows = %d, want 3 fresh rows", remaining)
	}
	var freshTypes int
	if err := ss.db.QueryRow("SELECT COUNT(*) FROM api_key_quota_usage WHERE api_key_hash = ?", hashAPIKey("fresh")).Scan(&freshTypes); err != nil {
		t.Fatalf("count fresh rows: %v", err)
	}
	if freshTypes != 3 {
		t.Fatalf("fresh quota rows = %d, want 3", freshTypes)
	}

	// retention_days=0 keeps audit rows but still prunes stale quota counters.
	if err := ss.InsertAudits(ctx, []logger.AuditEntry{oldEntry}); err != nil {
		t.Fatalf("reinsert old audit: %v", err)
	}
	insertQuota("minute", "stale2", now.Add(-48*time.Hour))
	if err := ss.Prune(ctx, now, 0); err != nil {
		t.Fatalf("prune with retention 0: %v", err)
	}
	_, total, err = ss.QueryAudits(ctx, AuditFilter{})
	if err != nil {
		t.Fatalf("query after retention 0 prune: %v", err)
	}
	if total != 2 {
		t.Fatalf("audit rows after retention 0 prune = %d, want 2", total)
	}
	if err := ss.db.QueryRow("SELECT COUNT(*) FROM api_key_quota_usage WHERE api_key_hash = ?", hashAPIKey("stale2")).Scan(&remaining); err != nil {
		t.Fatalf("count stale2 rows: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("stale2 quota rows = %d, want 0", remaining)
	}
}

func TestPostgresStore(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := Open(Options{Driver: "postgres", DSN: dsn})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	defer store.Close()
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("postgres migrate: %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("postgres second migrate: %v", err)
	}
	uniq := fmt.Sprintf("pg-test-%d", time.Now().UnixNano())
	key := uniq + "-key"
	concKey := uniq + "-conc"
	usageKey := uniq + "-usage"
	ss := store.(*sqlStore)
	defer func() {
		_, _ = ss.db.ExecContext(context.Background(), ss.q("DELETE FROM request_audits WHERE api_key_name = ?"), uniq)
		for _, k := range []string{key, concKey, usageKey} {
			_, _ = ss.db.ExecContext(context.Background(), ss.q("DELETE FROM api_key_quota_usage WHERE api_key_hash = ?"), hashAPIKey(k))
		}
	}()

	base := time.Date(2026, 5, 10, 10, 0, 0, 0, time.UTC)
	e1 := sampleEntry(uniq+"-1", base)
	e1.APIKeyName = uniq
	e2 := sampleEntry(uniq+"-2", base.Add(time.Minute))
	e2.APIKeyName = uniq
	e2.Endpoint = "/v1/messages"
	e2.Model = "m2"
	e2.Format = "claude"
	e2.UpstreamFormat = "openai"
	e2.IsStream = false
	e2.StatusCode = 429
	e2.Error = "rate limited"
	e2.AttemptedChannels = nil
	e2.CacheTokensByModality = nil
	e2.ThoughtsTokensByModality = nil
	e3 := sampleEntry(uniq+"-3", base.Add(2*time.Minute))
	e3.APIKeyName = uniq
	e3.Endpoint = "/v1/responses/compact"
	e3.StatusCode = 500
	e3.Error = "boom"
	duplicate := sampleEntry(uniq+"-1", base.Add(5*time.Minute))
	duplicate.APIKeyName = uniq
	duplicate.Model = "overwritten"
	if err := store.InsertAudits(ctx, []logger.AuditEntry{e1, e2, e3, duplicate}); err != nil {
		t.Fatalf("postgres insert audits: %v", err)
	}
	entries, total, err := store.QueryAudits(ctx, AuditFilter{APIKeyName: uniq, OrderDesc: true})
	if err != nil {
		t.Fatalf("postgres query audits: %v", err)
	}
	if total != 3 || len(entries) != 3 {
		t.Fatalf("unexpected postgres audit totals: total=%d len=%d", total, len(entries))
	}
	if entries[0].RequestID != uniq+"-3" || entries[1].RequestID != uniq+"-2" || entries[2].RequestID != uniq+"-1" {
		t.Fatalf("unexpected postgres audit order: %v, %v, %v", entries[0].RequestID, entries[1].RequestID, entries[2].RequestID)
	}
	if !reflect.DeepEqual(entries[2], e1) {
		t.Fatalf("postgres audit roundtrip mismatch:\ngot:  %+v\nwant: %+v", entries[2], e1)
	}
	if entries[1].CacheTokensByModality != nil || entries[1].AttemptedChannels != nil || entries[1].Error != "rate limited" {
		t.Fatalf("postgres nil/error fields mismatch: %+v", entries[1])
	}
	page, total, err := store.QueryAudits(ctx, AuditFilter{APIKeyName: uniq, OrderDesc: true, Limit: 1, Offset: 1})
	if err != nil || total != 3 || len(page) != 1 || page[0].RequestID != uniq+"-2" {
		t.Fatalf("postgres audit paging mismatch: total=%d page=%+v err=%v", total, page, err)
	}
	msgs, total, err := store.QueryAudits(ctx, AuditFilter{APIKeyName: uniq, Endpoint: "/v1/messages"})
	if err != nil || total != 1 || len(msgs) != 1 || msgs[0].RequestID != uniq+"-2" {
		t.Fatalf("postgres endpoint filter mismatch: total=%d entries=%+v err=%v", total, msgs, err)
	}
	formatted, total, err := store.QueryAudits(ctx, AuditFilter{APIKeyName: uniq, Format: "claude"})
	if err != nil || total != 1 || len(formatted) != 1 || formatted[0].RequestID != uniq+"-2" {
		t.Fatalf("postgres format filter mismatch: total=%d entries=%+v err=%v", total, formatted, err)
	}

	stats, err := store.StatsSnapshot(ctx, 9)
	if err != nil {
		t.Fatalf("postgres stats snapshot: %v", err)
	}
	statsKeys, _ := stats["keys"].([]map[string]any)
	var keyStats map[string]any
	for _, k := range statsKeys {
		if k["name"] == uniq {
			keyStats = k
			break
		}
	}
	if keyStats == nil || keyStats["requests"] != int64(3) || keyStats["input_tokens"] != int64(33) ||
		keyStats["output_tokens"] != int64(21) {
		t.Fatalf("unexpected postgres stats for test key: %+v", keyStats)
	}
	models, _ := keyStats["models"].(map[string]any)
	m1, _ := models["m1"].(map[string]any)
	m2, _ := models["m2"].(map[string]any)
	if m1 == nil || m1["requests"] != int64(2) || m2 == nil || m2["requests"] != int64(1) {
		t.Fatalf("unexpected postgres model stats: %+v", models)
	}

	now := time.Date(2026, 5, 10, 12, 30, 0, 0, time.UTC)
	limits := QuotaLimits{Name: "pg", RPM: 1}
	if err := store.ReserveQuota(ctx, key, limits, now); err != nil {
		t.Fatalf("postgres reserve 1: %v", err)
	}
	err = store.ReserveQuota(ctx, key, limits, now)
	var qle *QuotaLimitError
	if !errors.As(err, &qle) || qle.Scope != "rpm" {
		t.Fatalf("expected postgres rpm error, got %v", err)
	}
	if err := store.AddQuotaUsage(ctx, key, QuotaUsage{InputTokens: 7, OutputTokens: 3}, now); err != nil {
		t.Fatalf("postgres add usage: %v", err)
	}
	snap, err := store.QuotaStatus(ctx, key, now)
	if err != nil {
		t.Fatalf("postgres quota status: %v", err)
	}
	if snap.MinuteRequests != 1 || snap.MinuteTokens != 10 || snap.DayTokens != 10 || snap.MonthTokens != 10 {
		t.Fatalf("unexpected postgres quota snapshot: %+v", snap)
	}

	const workers = 25
	const rpm = 10
	var wg sync.WaitGroup
	var okCount, rpmCount, otherCount atomic.Int64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := store.ReserveQuota(ctx, concKey, QuotaLimits{Name: "pg", RPM: rpm}, now)
			if err == nil {
				okCount.Add(1)
				return
			}
			var qle *QuotaLimitError
			if errors.As(err, &qle) && qle.Scope == "rpm" {
				rpmCount.Add(1)
				return
			}
			otherCount.Add(1)
		}()
	}
	wg.Wait()
	if okCount.Load() != rpm || rpmCount.Load() != workers-rpm || otherCount.Load() != 0 {
		t.Fatalf("postgres concurrent reserve results ok=%d rpm=%d other=%d", okCount.Load(), rpmCount.Load(), otherCount.Load())
	}
	snap, err = store.QuotaStatus(ctx, concKey, now)
	if err != nil || snap.MinuteRequests != rpm {
		t.Fatalf("postgres concurrent quota snapshot=%+v err=%v", snap, err)
	}
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := store.AddQuotaUsage(ctx, usageKey, QuotaUsage{InputTokens: 3, OutputTokens: 2}, now); err != nil {
				t.Errorf("postgres concurrent add usage: %v", err)
			}
		}()
	}
	wg.Wait()
	snap, err = store.QuotaStatus(ctx, usageKey, now)
	if err != nil || snap.MinuteTokens != 50 || snap.DayTokens != 50 || snap.MonthTokens != 50 ||
		snap.MinuteBreakdown.InputTokens != 30 || snap.MinuteBreakdown.OutputTokens != 20 {
		t.Fatalf("postgres concurrent usage snapshot=%+v err=%v", snap, err)
	}
}
