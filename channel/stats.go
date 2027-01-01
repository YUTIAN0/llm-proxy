package channel

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/llm-proxy/config"
)

type ModelStat struct {
	Model                    string
	InputTokens              int64
	OutputTokens             int64
	CacheReadTokens          int64
	CacheCreationTokens      int64
	CacheCreation5MTokens    int64
	CacheCreation1HTokens    int64
	ReasoningTokens          int64
	InputAudioTokens         int64
	InputImageTokens         int64
	InputTextTokens          int64
	OutputAudioTokens        int64
	OutputTextTokens         int64
	AcceptedPredictionTokens int64
	RejectedPredictionTokens int64
	ToolUsePromptTokens      int64
	CacheTokensByModality    map[string]int64
	ThoughtsTokensByModality map[string]int64
	Requests                 int64
}

type KeyStat struct {
	Name                     string
	InputTokens              int64
	OutputTokens             int64
	CacheReadTokens          int64
	CacheCreationTokens      int64
	CacheCreation5MTokens    int64
	CacheCreation1HTokens    int64
	ReasoningTokens          int64
	InputAudioTokens         int64
	InputImageTokens         int64
	InputTextTokens          int64
	OutputAudioTokens        int64
	OutputTextTokens         int64
	AcceptedPredictionTokens int64
	RejectedPredictionTokens int64
	ToolUsePromptTokens      int64
	CacheTokensByModality    map[string]int64
	ThoughtsTokensByModality map[string]int64
	Requests                 int64
	ModelStats               map[string]*ModelStat
}

// UsageStats carries normalized token counts for one request.
type UsageStats struct {
	InputTokens              int
	OutputTokens             int
	CacheReadTokens          int
	CacheCreationTokens      int
	CacheCreation5MTokens    int
	CacheCreation1HTokens    int
	ReasoningTokens          int
	InputAudioTokens         int
	InputImageTokens         int
	InputTextTokens          int
	OutputAudioTokens        int
	OutputTextTokens         int
	AcceptedPredictionTokens int
	RejectedPredictionTokens int
	ToolUsePromptTokens      int
	CacheTokensByModality    map[string]int
	ThoughtsTokensByModality map[string]int
}

type StatsManager struct {
	mu           sync.Mutex
	keyStats     map[string]*KeyStat
	windowReqs   int64
	interval     time.Duration
	countTrigger int
	stopCh       chan struct{}
	stopOnce     sync.Once
	startTime    time.Time
	periodStart  time.Time
}

var (
	statsManager   *StatsManager
	statsManagerMu sync.RWMutex
)

func InitStats(cfg config.StatsConfig) {
	statsManagerMu.Lock()
	old := statsManager
	statsManager = nil
	statsManagerMu.Unlock()
	if old != nil {
		old.stopOnce.Do(func() { close(old.stopCh) })
	}

	if !cfg.Enabled {
		return
	}

	sm := &StatsManager{
		keyStats:     make(map[string]*KeyStat),
		countTrigger: cfg.RequestCount,
		stopCh:       make(chan struct{}),
		startTime:    time.Now(),
		periodStart:  time.Now(),
	}

	if cfg.Interval != "" {
		d, err := time.ParseDuration(cfg.Interval)
		if err == nil {
			sm.interval = d
		}
	}

	statsManagerMu.Lock()
	statsManager = sm
	statsManagerMu.Unlock()

	if sm.interval > 0 {
		go sm.runTicker()
	}
}

// StopStats stops the background stats ticker without discarding accumulated
// in-memory statistics. Used during graceful shutdown.
func StopStats() {
	statsManagerMu.Lock()
	old := statsManager
	statsManager = nil
	statsManagerMu.Unlock()
	if old != nil {
		old.stopOnce.Do(func() { close(old.stopCh) })
	}
}

// StatsSnapshot returns a copy of the in-memory stats manager state.
func StatsSnapshot() map[string]any {
	sm := getStatsManager()
	if sm == nil {
		return nil
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	keys := make([]string, 0, len(sm.keyStats))
	for name := range sm.keyStats {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	result := make([]map[string]any, 0, len(keys))
	for _, name := range keys {
		ks := sm.keyStats[name]
		models := make(map[string]any, len(ks.ModelStats))
		for model, ms := range ks.ModelStats {
			models[model] = map[string]any{
				"requests":                    ms.Requests,
				"input_tokens":                ms.InputTokens,
				"output_tokens":               ms.OutputTokens,
				"cache_read_tokens":           ms.CacheReadTokens,
				"cache_creation_tokens":       ms.CacheCreationTokens,
				"cache_creation_5m_tokens":    ms.CacheCreation5MTokens,
				"cache_creation_1h_tokens":    ms.CacheCreation1HTokens,
				"cache_hit_rate":              cacheHitRate(ms.CacheReadTokens, ms.InputTokens),
				"reasoning_tokens":            ms.ReasoningTokens,
				"input_audio_tokens":          ms.InputAudioTokens,
				"input_image_tokens":          ms.InputImageTokens,
				"input_text_tokens":           ms.InputTextTokens,
				"output_audio_tokens":         ms.OutputAudioTokens,
				"output_text_tokens":          ms.OutputTextTokens,
				"accepted_prediction_tokens":  ms.AcceptedPredictionTokens,
				"rejected_prediction_tokens":  ms.RejectedPredictionTokens,
				"tool_use_prompt_tokens":      ms.ToolUsePromptTokens,
				"cache_tokens_by_modality":    copyModalityCounts(ms.CacheTokensByModality),
				"thoughts_tokens_by_modality": copyModalityCounts(ms.ThoughtsTokensByModality),
			}
		}
		result = append(result, map[string]any{
			"name":                        ks.Name,
			"requests":                    ks.Requests,
			"input_tokens":                ks.InputTokens,
			"output_tokens":               ks.OutputTokens,
			"cache_read_tokens":           ks.CacheReadTokens,
			"cache_creation_tokens":       ks.CacheCreationTokens,
			"cache_creation_5m_tokens":    ks.CacheCreation5MTokens,
			"cache_creation_1h_tokens":    ks.CacheCreation1HTokens,
			"cache_hit_rate":              cacheHitRate(ks.CacheReadTokens, ks.InputTokens),
			"reasoning_tokens":            ks.ReasoningTokens,
			"input_audio_tokens":          ks.InputAudioTokens,
			"input_image_tokens":          ks.InputImageTokens,
			"input_text_tokens":           ks.InputTextTokens,
			"output_audio_tokens":         ks.OutputAudioTokens,
			"output_text_tokens":          ks.OutputTextTokens,
			"accepted_prediction_tokens":  ks.AcceptedPredictionTokens,
			"rejected_prediction_tokens":  ks.RejectedPredictionTokens,
			"tool_use_prompt_tokens":      ks.ToolUsePromptTokens,
			"cache_tokens_by_modality":    copyModalityCounts(ks.CacheTokensByModality),
			"thoughts_tokens_by_modality": copyModalityCounts(ks.ThoughtsTokensByModality),
			"models":                      models,
		})
	}
	return map[string]any{
		"uptime_seconds": int64(time.Since(sm.startTime).Seconds()),
		"keys":           result,
	}
}

func getStatsManager() *StatsManager {
	statsManagerMu.RLock()
	sm := statsManager
	statsManagerMu.RUnlock()
	return sm
}

func mergeModalityCounts(dst map[string]int64, src map[string]int) map[string]int64 {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string]int64, len(src))
	}
	for k, v := range src {
		dst[k] += int64(v)
	}
	return dst
}

func copyModalityCounts(src map[string]int64) map[string]int64 {
	if len(src) == 0 {
		return map[string]int64{}
	}
	out := make(map[string]int64, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func RecordStats(keyName, model string, inputTokens, outputTokens int) {
	RecordUsage(keyName, model, UsageStats{InputTokens: inputTokens, OutputTokens: outputTokens})
}

// RecordUsage records normalized token usage and breakdowns for a key and model.
func cacheHitRate(read, input int64) float64 {
	if input <= 0 || read <= 0 {
		return 0
	}
	return float64(read) / float64(input)
}

func RecordUsage(keyName, model string, usage UsageStats) {
	sm := getStatsManager()
	if sm == nil {
		return
	}

	if keyName == "" {
		keyName = "(anonymous)"
	}
	if model == "" {
		model = "(unknown)"
	}

	sm.mu.Lock()
	stat, ok := sm.keyStats[keyName]
	if !ok {
		stat = &KeyStat{Name: keyName, ModelStats: make(map[string]*ModelStat)}
		sm.keyStats[keyName] = stat
	}
	stat.InputTokens += int64(usage.InputTokens)
	stat.OutputTokens += int64(usage.OutputTokens)
	stat.CacheReadTokens += int64(usage.CacheReadTokens)
	stat.CacheCreationTokens += int64(usage.CacheCreationTokens)
	stat.CacheCreation5MTokens += int64(usage.CacheCreation5MTokens)
	stat.CacheCreation1HTokens += int64(usage.CacheCreation1HTokens)
	stat.ReasoningTokens += int64(usage.ReasoningTokens)
	stat.InputAudioTokens += int64(usage.InputAudioTokens)
	stat.InputImageTokens += int64(usage.InputImageTokens)
	stat.InputTextTokens += int64(usage.InputTextTokens)
	stat.OutputAudioTokens += int64(usage.OutputAudioTokens)
	stat.OutputTextTokens += int64(usage.OutputTextTokens)
	stat.AcceptedPredictionTokens += int64(usage.AcceptedPredictionTokens)
	stat.RejectedPredictionTokens += int64(usage.RejectedPredictionTokens)
	stat.ToolUsePromptTokens += int64(usage.ToolUsePromptTokens)
	stat.CacheTokensByModality = mergeModalityCounts(stat.CacheTokensByModality, usage.CacheTokensByModality)
	stat.ThoughtsTokensByModality = mergeModalityCounts(stat.ThoughtsTokensByModality, usage.ThoughtsTokensByModality)
	stat.Requests++

	ms, ok := stat.ModelStats[model]
	if !ok {
		ms = &ModelStat{Model: model}
		stat.ModelStats[model] = ms
	}
	ms.InputTokens += int64(usage.InputTokens)
	ms.OutputTokens += int64(usage.OutputTokens)
	ms.CacheReadTokens += int64(usage.CacheReadTokens)
	ms.CacheCreationTokens += int64(usage.CacheCreationTokens)
	ms.CacheCreation5MTokens += int64(usage.CacheCreation5MTokens)
	ms.CacheCreation1HTokens += int64(usage.CacheCreation1HTokens)
	ms.ReasoningTokens += int64(usage.ReasoningTokens)
	ms.InputAudioTokens += int64(usage.InputAudioTokens)
	ms.InputImageTokens += int64(usage.InputImageTokens)
	ms.InputTextTokens += int64(usage.InputTextTokens)
	ms.OutputAudioTokens += int64(usage.OutputAudioTokens)
	ms.OutputTextTokens += int64(usage.OutputTextTokens)
	ms.AcceptedPredictionTokens += int64(usage.AcceptedPredictionTokens)
	ms.RejectedPredictionTokens += int64(usage.RejectedPredictionTokens)
	ms.ToolUsePromptTokens += int64(usage.ToolUsePromptTokens)
	ms.CacheTokensByModality = mergeModalityCounts(ms.CacheTokensByModality, usage.CacheTokensByModality)
	ms.ThoughtsTokensByModality = mergeModalityCounts(ms.ThoughtsTokensByModality, usage.ThoughtsTokensByModality)
	ms.Requests++
	sm.windowReqs++
	shouldPrint := false
	if sm.countTrigger > 0 && sm.windowReqs >= int64(sm.countTrigger) {
		sm.windowReqs = 0
		shouldPrint = true
	}
	sm.mu.Unlock()

	if shouldPrint {
		sm.printAndReset()
	}
}

func (sm *StatsManager) runTicker() {
	ticker := time.NewTicker(sm.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			sm.mu.Lock()
			sm.windowReqs = 0
			sm.mu.Unlock()
			sm.printAndReset()
		case <-sm.stopCh:
			return
		}
	}
}

func (sm *StatsManager) printAndReset() {
	sm.mu.Lock()

	if len(sm.keyStats) == 0 {
		sm.periodStart = time.Now()
		sm.mu.Unlock()
		return
	}

	upTime := time.Since(sm.startTime).Truncate(time.Second)
	period := time.Since(sm.periodStart).Truncate(time.Second)
	trigger := fmt.Sprintf("uptime:%s interval:%s", upTime, period)

	// Collect rows
	type row struct {
		key         string
		model       string
		reqs        int64
		inTok       int64
		outTok      int64
		cacheRead   int64
		cacheCreate int64
		reasoning   int64
	}
	var rows []row
	var totalInput, totalOutput, totalCacheRead, totalCacheCreate, totalReasoning, totalReqs int64

	sortKeys := make([]string, 0, len(sm.keyStats))
	for name := range sm.keyStats {
		sortKeys = append(sortKeys, name)
	}
	sort.Strings(sortKeys)

	for _, name := range sortKeys {
		s := sm.keyStats[name]
		rows = append(rows, row{
			key: s.Name, reqs: s.Requests, inTok: s.InputTokens, outTok: s.OutputTokens,
			cacheRead: s.CacheReadTokens, cacheCreate: s.CacheCreationTokens, reasoning: s.ReasoningTokens,
		})

		if len(s.ModelStats) > 0 {
			modelKeys := make([]string, 0, len(s.ModelStats))
			for m := range s.ModelStats {
				modelKeys = append(modelKeys, m)
			}
			sort.Strings(modelKeys)

			for _, m := range modelKeys {
				ms := s.ModelStats[m]
				rows = append(rows, row{
					model: ms.Model, reqs: ms.Requests, inTok: ms.InputTokens, outTok: ms.OutputTokens,
					cacheRead: ms.CacheReadTokens, cacheCreate: ms.CacheCreationTokens, reasoning: ms.ReasoningTokens,
				})
			}
		}

		totalInput += s.InputTokens
		totalOutput += s.OutputTokens
		totalCacheRead += s.CacheReadTokens
		totalCacheCreate += s.CacheCreationTokens
		totalReasoning += s.ReasoningTokens
		totalReqs += s.Requests
	}

	// Calculate column widths
	maxKey := 20
	maxModel := 25
	for _, r := range rows {
		if r.key != "" {
			l := len(fmt.Sprintf("api_key:%s", r.key))
			if l > maxKey {
				maxKey = l
			}
		}
		if r.model != "" {
			l := len(fmt.Sprintf("model:%s", r.model))
			if l > maxModel {
				maxModel = l
			}
		}
	}

	// Build table
	b := &strings.Builder{}
	b.WriteString(fmt.Sprintf("\n[stats] === %s ===\n", trigger))

	border := fmt.Sprintf("[stats] +-%s+-%s+--------+------------+-------------+------------+------------+------------+\n",
		strings.Repeat("-", maxKey), strings.Repeat("-", maxModel))
	b.WriteString(border)
	b.WriteString(fmt.Sprintf("[stats] |-%s|-%s| %6s | %10s | %11s | %10s | %10s | %10s |\n",
		strings.Repeat("-", maxKey), strings.Repeat("-", maxModel),
		"reqs", "in", "out", "cache_rd", "cache_wr", "reason"))
	b.WriteString(border)

	for _, r := range rows {
		if r.key != "" {
			b.WriteString(fmt.Sprintf("[stats] |%-*s| %-*s | %6d | %10d | %11d | %10d | %10d | %10d |\n",
				maxKey, "api_key:"+r.key, maxModel, "", r.reqs, r.inTok, r.outTok, r.cacheRead, r.cacheCreate, r.reasoning))
		} else {
			b.WriteString(fmt.Sprintf("[stats] | %-*s| %-*s | %6d | %10d | %11d | %10d | %10d | %10d |\n",
				maxKey, "", maxModel, "model:"+r.model, r.reqs, r.inTok, r.outTok, r.cacheRead, r.cacheCreate, r.reasoning))
		}
	}

	b.WriteString(border)
	b.WriteString(fmt.Sprintf("[stats] | %-*s| %-*s | %6d | %10d | %11d | %10d | %10d | %10d |\n",
		maxKey, "(total)", maxModel, "", totalReqs, totalInput, totalOutput, totalCacheRead, totalCacheCreate, totalReasoning))
	b.WriteString(border)
	b.WriteString("\n")

	// Update period start for the next output, keep keyStats accumulating from startup.
	// Release the lock before logging so slow log writers do not block request accounting.
	sm.periodStart = time.Now()
	output := b.String()
	sm.mu.Unlock()

	log.Print(output)
}
