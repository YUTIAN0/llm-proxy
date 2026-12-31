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
	Model        string
	InputTokens  int64
	OutputTokens int64
	Requests     int64
}

type KeyStat struct {
	Name         string
	InputTokens  int64
	OutputTokens int64
	Requests     int64
	ModelStats   map[string]*ModelStat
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
				"requests":      ms.Requests,
				"input_tokens":  ms.InputTokens,
				"output_tokens": ms.OutputTokens,
			}
		}
		result = append(result, map[string]any{
			"name":          ks.Name,
			"requests":      ks.Requests,
			"input_tokens":  ks.InputTokens,
			"output_tokens": ks.OutputTokens,
			"models":        models,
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

func RecordStats(keyName, model string, inputTokens, outputTokens int) {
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
	stat.InputTokens += int64(inputTokens)
	stat.OutputTokens += int64(outputTokens)
	stat.Requests++

	ms, ok := stat.ModelStats[model]
	if !ok {
		ms = &ModelStat{Model: model}
		stat.ModelStats[model] = ms
	}
	ms.InputTokens += int64(inputTokens)
	ms.OutputTokens += int64(outputTokens)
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
		key    string
		model  string
		reqs   int64
		inTok  int64
		outTok int64
	}
	var rows []row
	var totalInput, totalOutput, totalReqs int64

	sortKeys := make([]string, 0, len(sm.keyStats))
	for name := range sm.keyStats {
		sortKeys = append(sortKeys, name)
	}
	sort.Strings(sortKeys)

	for _, name := range sortKeys {
		s := sm.keyStats[name]
		rows = append(rows, row{key: s.Name, reqs: s.Requests, inTok: s.InputTokens, outTok: s.OutputTokens})

		if len(s.ModelStats) > 0 {
			modelKeys := make([]string, 0, len(s.ModelStats))
			for m := range s.ModelStats {
				modelKeys = append(modelKeys, m)
			}
			sort.Strings(modelKeys)

			for _, m := range modelKeys {
				ms := s.ModelStats[m]
				rows = append(rows, row{model: ms.Model, reqs: ms.Requests, inTok: ms.InputTokens, outTok: ms.OutputTokens})
			}
		}

		totalInput += s.InputTokens
		totalOutput += s.OutputTokens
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

	border := fmt.Sprintf("[stats] +-%s+-%s+--------+------------+-------------+\n",
		strings.Repeat("-", maxKey), strings.Repeat("-", maxModel))
	b.WriteString(border)
	b.WriteString(fmt.Sprintf("[stats] |-%s|-%s| %6s | %10s | %11s |\n",
		strings.Repeat("-", maxKey), strings.Repeat("-", maxModel), "reqs", "in", "out"))
	b.WriteString(border)

	for _, r := range rows {
		if r.key != "" {
			b.WriteString(fmt.Sprintf("[stats] |%-*s| %-*s | %6d | %10d | %11d |\n",
				maxKey, "api_key:"+r.key, maxModel, "", r.reqs, r.inTok, r.outTok))
		} else {
			b.WriteString(fmt.Sprintf("[stats] | %-*s| %-*s | %6d | %10d | %11d |\n",
				maxKey, "", maxModel, "model:"+r.model, r.reqs, r.inTok, r.outTok))
		}
	}

	b.WriteString(border)
	b.WriteString(fmt.Sprintf("[stats] | %-*s| %-*s | %6d | %10d | %11d |\n",
		maxKey, "(total)", maxModel, "", totalReqs, totalInput, totalOutput))
	b.WriteString(border)
	b.WriteString("\n")

	// Update period start for the next output, keep keyStats accumulating from startup.
	// Release the lock before logging so slow log writers do not block request accounting.
	sm.periodStart = time.Now()
	output := b.String()
	sm.mu.Unlock()

	log.Print(output)
}
