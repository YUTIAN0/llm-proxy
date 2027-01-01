package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
)

type persistentKeyStat struct {
	requests                 int64
	inputTokens              int64
	outputTokens             int64
	cacheReadTokens          int64
	cacheCreationTokens      int64
	cacheCreation5MTokens    int64
	cacheCreation1HTokens    int64
	reasoningTokens          int64
	inputAudioTokens         int64
	inputImageTokens         int64
	inputTextTokens          int64
	outputAudioTokens        int64
	outputTextTokens         int64
	acceptedPredictionTokens int64
	rejectedPredictionTokens int64
	toolUsePromptTokens      int64
	cacheTokensByModality    map[string]int64
	thoughtsTokensByModality map[string]int64
	models                   map[string]*persistentKeyStat
}

func mergeIntMap64(dst map[string]int64, src map[string]int) map[string]int64 {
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

func (s *persistentKeyStat) addCounters(
	in, out, cacheRead, cacheCreate, cacheCreate5m, cacheCreate1h, reasoning,
	inAudio, inImage, inText, outAudio, outText,
	accepted, rejected, toolUse int64,
) {
	s.requests++
	s.inputTokens += in
	s.outputTokens += out
	s.cacheReadTokens += cacheRead
	s.cacheCreationTokens += cacheCreate
	s.cacheCreation5MTokens += cacheCreate5m
	s.cacheCreation1HTokens += cacheCreate1h
	s.reasoningTokens += reasoning
	s.inputAudioTokens += inAudio
	s.inputImageTokens += inImage
	s.inputTextTokens += inText
	s.outputAudioTokens += outAudio
	s.outputTextTokens += outText
	s.acceptedPredictionTokens += accepted
	s.rejectedPredictionTokens += rejected
	s.toolUsePromptTokens += toolUse
}

func modalityMapValue(m map[string]int64) map[string]int64 {
	if len(m) == 0 {
		return map[string]int64{}
	}
	return m
}

func (s *persistentKeyStat) toMap(name string, includeModels bool) map[string]any {
	out := map[string]any{
		"requests":                    s.requests,
		"input_tokens":                s.inputTokens,
		"output_tokens":               s.outputTokens,
		"cache_read_tokens":           s.cacheReadTokens,
		"cache_creation_tokens":       s.cacheCreationTokens,
		"cache_creation_5m_tokens":    s.cacheCreation5MTokens,
		"cache_creation_1h_tokens":    s.cacheCreation1HTokens,
		"cache_hit_rate":              cacheHitRate(s.cacheReadTokens, s.inputTokens),
		"reasoning_tokens":            s.reasoningTokens,
		"input_audio_tokens":          s.inputAudioTokens,
		"input_image_tokens":          s.inputImageTokens,
		"input_text_tokens":           s.inputTextTokens,
		"output_audio_tokens":         s.outputAudioTokens,
		"output_text_tokens":          s.outputTextTokens,
		"accepted_prediction_tokens":  s.acceptedPredictionTokens,
		"rejected_prediction_tokens":  s.rejectedPredictionTokens,
		"tool_use_prompt_tokens":      s.toolUsePromptTokens,
		"cache_tokens_by_modality":    modalityMapValue(s.cacheTokensByModality),
		"thoughts_tokens_by_modality": modalityMapValue(s.thoughtsTokensByModality),
	}
	if includeModels {
		out["name"] = name
		models := make(map[string]any, len(s.models))
		for model, ms := range s.models {
			models[model] = ms.toMap(model, false)
		}
		out["models"] = models
	}
	return out
}

func cacheHitRate(read, input int64) float64 {
	if read <= 0 || input <= 0 {
		return 0
	}
	return float64(read) / float64(input)
}

// StatsSnapshot returns cumulative per-key/model usage derived from persisted
// request audits, matching channel.StatsSnapshot's JSON shape.
func (s *sqlStore) StatsSnapshot(ctx context.Context, uptimeSeconds int64) (map[string]any, error) {
	query := `SELECT api_key_name, model,
		in_tokens, out_tokens, cache_read_tokens, cache_creation_tokens,
		cache_creation_5m_tokens, cache_creation_1h_tokens, reasoning_tokens,
		input_audio_tokens, input_image_tokens, input_text_tokens, output_audio_tokens, output_text_tokens,
		accepted_prediction_tokens, rejected_prediction_tokens, tool_use_prompt_tokens,
		cache_tokens_by_modality, thoughts_tokens_by_modality
		FROM request_audits`
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("query persistent stats: %w", err)
	}
	defer rows.Close()

	keyStats := make(map[string]*persistentKeyStat)
	for rows.Next() {
		var (
			keyName, model                                                           string
			in, out, cacheRead, cacheCreate, cacheCreate5m, cacheCreate1h, reasoning int64
			inAudio, inImage, inText, outAudio, outText                              int64
			accepted, rejected, toolUse                                              int64
			cacheModJSON, thoughtsModJSON                                            string
		)
		if err := rows.Scan(
			&keyName, &model,
			&in, &out, &cacheRead, &cacheCreate, &cacheCreate5m, &cacheCreate1h, &reasoning,
			&inAudio, &inImage, &inText, &outAudio, &outText,
			&accepted, &rejected, &toolUse,
			&cacheModJSON, &thoughtsModJSON,
		); err != nil {
			return nil, fmt.Errorf("scan persistent stats: %w", err)
		}
		if keyName == "" {
			keyName = "(anonymous)"
		}
		if model == "" {
			model = "(unknown)"
		}
		ks := keyStats[keyName]
		if ks == nil {
			ks = &persistentKeyStat{models: make(map[string]*persistentKeyStat)}
			keyStats[keyName] = ks
		}
		ks.addCounters(in, out, cacheRead, cacheCreate, cacheCreate5m, cacheCreate1h, reasoning,
			inAudio, inImage, inText, outAudio, outText, accepted, rejected, toolUse)
		ms := ks.models[model]
		if ms == nil {
			ms = &persistentKeyStat{}
			ks.models[model] = ms
		}
		ms.addCounters(in, out, cacheRead, cacheCreate, cacheCreate5m, cacheCreate1h, reasoning,
			inAudio, inImage, inText, outAudio, outText, accepted, rejected, toolUse)
		if cacheModJSON != "" {
			var m map[string]int
			if json.Unmarshal([]byte(cacheModJSON), &m) == nil {
				ks.cacheTokensByModality = mergeIntMap64(ks.cacheTokensByModality, m)
				ms.cacheTokensByModality = mergeIntMap64(ms.cacheTokensByModality, m)
			}
		}
		if thoughtsModJSON != "" {
			var m map[string]int
			if json.Unmarshal([]byte(thoughtsModJSON), &m) == nil {
				ks.thoughtsTokensByModality = mergeIntMap64(ks.thoughtsTokensByModality, m)
				ms.thoughtsTokensByModality = mergeIntMap64(ms.thoughtsTokensByModality, m)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate persistent stats: %w", err)
	}
	keys := make([]string, 0, len(keyStats))
	for k := range keyStats {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	result := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		ks := keyStats[k]
		// Ensure model maps use stable output ordering through JSON encoding;
		// the inner maps carry the same values as in-memory StatsSnapshot.
		result = append(result, ks.toMap(k, true))
	}
	return map[string]any{
		"uptime_seconds": uptimeSeconds,
		"keys":           result,
	}, nil
}
