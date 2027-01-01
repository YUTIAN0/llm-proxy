package relay

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/metrics"
)

// TokenUsage tracks normalized token accounting for one request or attempt.
// InputTokens is the total input token count including cache read and cache
// creation tokens. OutputTokens includes reasoning tokens.
// CacheReadTokens and CacheCreationTokens are subsets of InputTokens;
// ReasoningTokens is a subset of OutputTokens.
type TokenUsage struct {
	InputTokens              int
	OutputTokens             int
	TotalTokens              int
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
	CacheTokensDetails       map[string]int
	ThoughtsTokensDetails    map[string]int
}

// TokenDetailsFromUsage converts relay usage into the metrics detail payload.
func TokenDetailsFromUsage(u *TokenUsage) metrics.TokenDetails {
	if u == nil {
		return metrics.TokenDetails{}
	}
	d := metrics.TokenDetails{
		InputAudioTokens:         u.InputAudioTokens,
		InputImageTokens:         u.InputImageTokens,
		InputTextTokens:          u.InputTextTokens,
		OutputAudioTokens:        u.OutputAudioTokens,
		OutputTextTokens:         u.OutputTextTokens,
		AcceptedPredictionTokens: u.AcceptedPredictionTokens,
		RejectedPredictionTokens: u.RejectedPredictionTokens,
		ToolUsePromptTokens:      u.ToolUsePromptTokens,
	}
	if len(u.CacheTokensDetails) > 0 {
		d.CacheTokensByModality = make(map[string]int, len(u.CacheTokensDetails))
		for k, v := range u.CacheTokensDetails {
			d.CacheTokensByModality[k] = v
		}
	}
	if len(u.ThoughtsTokensDetails) > 0 {
		d.ThoughtsTokensByModality = make(map[string]int, len(u.ThoughtsTokensDetails))
		for k, v := range u.ThoughtsTokensDetails {
			d.ThoughtsTokensByModality[k] = v
		}
	}
	return d
}

func asInt(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	case uint64:
		return int(t)
	case json.Number:
		i, _ := t.Int64()
		return int(i)
	}
	return 0
}

// usageInt extracts an integer from a nested map path, reporting whether the
// key exists. Nested maps are represented as map[string]any after JSON decoding.
func usageInt(m map[string]any, path ...string) (int, bool) {
	var cur any = m
	for _, key := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return 0, false
		}
		v, ok := mm[key]
		if !ok || v == nil {
			return 0, false
		}
		cur = v
	}
	switch t := cur.(type) {
	case float64:
		return int(t), true
	case int:
		return t, true
	case int64:
		return int(t), true
	case uint64:
		return int(t), true
	case json.Number:
		i, err := t.Int64()
		return int(i), err == nil
	}
	return 0, false
}

// applyOpenAIUsage parses OpenAI Chat and OpenAI Responses usage objects.
// prompt_tokens/input_tokens already represent total input, including cached
// tokens; completion_tokens/output_tokens include reasoning tokens.
func applyOpenAIUsage(dst *TokenUsage, usage map[string]any) {
	if dst == nil || usage == nil {
		return
	}
	changed := false
	inputSet, outputSet := false, false
	if v, ok := usageInt(usage, "prompt_tokens"); ok {
		dst.InputTokens = v
		inputSet, changed = true, true
	} else if v, ok := usageInt(usage, "input_tokens"); ok {
		dst.InputTokens = v
		inputSet, changed = true, true
	}
	if v, ok := usageInt(usage, "completion_tokens"); ok {
		dst.OutputTokens = v
		outputSet, changed = true, true
	} else if v, ok := usageInt(usage, "output_tokens"); ok {
		dst.OutputTokens = v
		outputSet, changed = true, true
	}
	if v, ok := usageInt(usage, "prompt_tokens_details", "cached_tokens"); ok {
		dst.CacheReadTokens = v
		changed = true
	} else if v, ok := usageInt(usage, "input_tokens_details", "cached_tokens"); ok {
		dst.CacheReadTokens = v
		changed = true
	} else if v, ok := usageInt(usage, "cached_tokens"); ok {
		dst.CacheReadTokens = v
		changed = true
	}
	if v, ok := usageInt(usage, "completion_tokens_details", "reasoning_tokens"); ok {
		dst.ReasoningTokens = v
		changed = true
	} else if v, ok := usageInt(usage, "output_tokens_details", "reasoning_tokens"); ok {
		dst.ReasoningTokens = v
		changed = true
	} else if v, ok := usageInt(usage, "reasoning_tokens"); ok {
		dst.ReasoningTokens = v
		changed = true
	}
	applyOpenAIDetailTokens(dst, usage)
	if v, ok := usageInt(usage, "total_tokens"); ok {
		dst.TotalTokens = v
	} else if changed && (inputSet || outputSet) {
		dst.TotalTokens = dst.InputTokens + dst.OutputTokens
	}
}

// applyOpenAIDetailTokens parses fine-grained modality and prediction token
// breakdowns from OpenAI Chat or Responses usage details objects.
func applyOpenAIDetailTokens(dst *TokenUsage, usage map[string]any) {
	inputDetails := []string{"prompt_tokens_details", "input_tokens_details"}
	outputDetails := []string{"completion_tokens_details", "output_tokens_details"}
	for _, base := range inputDetails {
		if v, ok := usageInt(usage, base, "audio_tokens"); ok {
			dst.InputAudioTokens = v
		}
		if v, ok := usageInt(usage, base, "image_tokens"); ok {
			dst.InputImageTokens = v
		}
		if v, ok := usageInt(usage, base, "text_tokens"); ok {
			dst.InputTextTokens = v
		}
	}
	for _, base := range outputDetails {
		if v, ok := usageInt(usage, base, "audio_tokens"); ok {
			dst.OutputAudioTokens = v
		}
		if v, ok := usageInt(usage, base, "text_tokens"); ok {
			dst.OutputTextTokens = v
		}
		if v, ok := usageInt(usage, base, "accepted_prediction_tokens"); ok {
			dst.AcceptedPredictionTokens = v
		}
		if v, ok := usageInt(usage, base, "rejected_prediction_tokens"); ok {
			dst.RejectedPredictionTokens = v
		}
	}
}

// applyClaudeUsage parses Claude usage objects. In the Claude API,
// input_tokens excludes cache tokens; normalized InputTokens adds cache
// creation and cache read tokens back in.
func applyClaudeUsage(dst *TokenUsage, usage map[string]any) {
	if dst == nil || usage == nil {
		return
	}
	rawInput, inputSet := usageInt(usage, "input_tokens")
	if !inputSet {
		rawInput = dst.InputTokens - dst.CacheReadTokens - dst.CacheCreationTokens
		if rawInput < 0 {
			rawInput = 0
		}
	}
	changed := inputSet
	if v, ok := usageInt(usage, "cache_read_input_tokens"); ok {
		dst.CacheReadTokens = v
		changed = true
	}
	cacheCreationSet := false
	if v, ok := usageInt(usage, "cache_creation_input_tokens"); ok {
		dst.CacheCreationTokens = v
		cacheCreationSet = true
		changed = true
	}
	breakdownSet := false
	if nested, ok := usage["cache_creation"].(map[string]any); ok {
		if v, ok := usageInt(nested, "ephemeral_5m_input_tokens"); ok {
			dst.CacheCreation5MTokens = v
			breakdownSet = true
		}
		if v, ok := usageInt(nested, "ephemeral_1h_input_tokens"); ok {
			dst.CacheCreation1HTokens = v
			breakdownSet = true
		}
	}
	if v, ok := usageInt(usage, "claude_cache_creation_5_m_tokens"); ok {
		dst.CacheCreation5MTokens = v
		breakdownSet = true
	}
	if v, ok := usageInt(usage, "claude_cache_creation_1_h_tokens"); ok {
		dst.CacheCreation1HTokens = v
		breakdownSet = true
	}
	if !cacheCreationSet && breakdownSet {
		dst.CacheCreationTokens = dst.CacheCreation5MTokens + dst.CacheCreation1HTokens
		changed = true
	}
	if v, ok := usageInt(usage, "output_tokens"); ok {
		dst.OutputTokens = v
		changed = true
	}
	totalSet := false
	if v, ok := usageInt(usage, "total_tokens"); ok {
		dst.TotalTokens = v
		totalSet = true
	}
	dst.InputTokens = rawInput + dst.CacheCreationTokens + dst.CacheReadTokens
	if !totalSet && changed {
		dst.TotalTokens = dst.InputTokens + dst.OutputTokens
	}
}

// applyGeminiUsage parses Gemini usageMetadata objects.
func applyGeminiUsage(dst *TokenUsage, usage map[string]any) {
	if dst == nil || usage == nil {
		return
	}
	prompt, hasPrompt := usageInt(usage, "promptTokenCount")
	candidates, hasCandidates := usageInt(usage, "candidatesTokenCount")
	thoughts, hasThoughts := usageInt(usage, "thoughtsTokenCount")
	total, hasTotal := usageInt(usage, "totalTokenCount")
	if hasPrompt {
		dst.InputTokens = prompt
	}
	if hasThoughts {
		dst.ReasoningTokens = thoughts
	}
	if hasCandidates || hasThoughts {
		dst.OutputTokens = candidates + thoughts
		if dst.OutputTokens == 0 && hasTotal && hasPrompt && total > prompt {
			dst.OutputTokens = total - prompt
		}
	}
	if v, ok := usageInt(usage, "cachedContentTokenCount"); ok {
		dst.CacheReadTokens = v
	}
	hasToolUse := false
	if v, ok := usageInt(usage, "toolUsePromptTokenCount"); ok {
		dst.ToolUsePromptTokens = v
		hasToolUse = true
	}
	if details := parseGeminiModalityDetails(usage["cacheTokensDetails"]); details != nil {
		dst.CacheTokensDetails = details
	}
	if details := parseGeminiModalityDetails(usage["thoughtsTokensDetails"]); details != nil {
		dst.ThoughtsTokensDetails = details
	}
	if hasTotal {
		dst.TotalTokens = total
	} else if hasPrompt || hasCandidates || hasThoughts || hasToolUse {
		dst.TotalTokens = dst.InputTokens + dst.OutputTokens + dst.ToolUsePromptTokens
	}
}

// parseGeminiModalityDetails converts Gemini's [{modality, tokenCount}]
// breakdown arrays into a modality->token map.
func parseGeminiModalityDetails(v any) map[string]int {
	items, ok := v.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	m := make(map[string]int)
	for _, item := range items {
		mm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		modality, _ := mm["modality"].(string)
		if modality == "" {
			modality = "UNKNOWN"
		}
		tokens, ok := usageInt(mm, "tokenCount")
		if !ok {
			continue
		}
		modality = strings.ToUpper(modality)
		m[modality] += tokens
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// applyResponsesUsage parses typed Responses usage, including cached,
// reasoning and fine-grained token details.
func applyResponsesUsage(dst *TokenUsage, usage *dto.ResponsesUsage) {
	if dst == nil || usage == nil {
		return
	}
	dst.InputTokens = usage.InputTokens
	dst.OutputTokens = usage.OutputTokens
	dst.TotalTokens = usage.TotalTokens
	if dst.TotalTokens == 0 {
		dst.TotalTokens = dst.InputTokens + dst.OutputTokens
	}
	if in := usage.InputTokensDetails; in != nil {
		dst.CacheReadTokens = in.CachedTokens
		dst.InputTextTokens = in.TextTokens
		dst.InputImageTokens = in.ImageTokens
		dst.InputAudioTokens = in.AudioTokens
	}
	if out := usage.OutputTokensDetails; out != nil {
		dst.ReasoningTokens = out.ReasoningTokens
		dst.OutputTextTokens = out.TextTokens
		dst.OutputAudioTokens = out.AudioTokens
		dst.AcceptedPredictionTokens = out.AcceptedPredictionTokens
		dst.RejectedPredictionTokens = out.RejectedPredictionTokens
	}
}

func isClaudeUsageMap(usage map[string]any) bool {
	if usage == nil {
		return false
	}
	for _, key := range []string{
		"cache_read_input_tokens",
		"cache_creation_input_tokens",
		"cache_creation",
		"claude_cache_creation_5_m_tokens",
		"claude_cache_creation_1_h_tokens",
	} {
		if _, ok := usage[key]; ok {
			return true
		}
	}
	return false
}

// applyGenericUsage detects the usage object shape and applies it.
func applyGenericUsage(dst *TokenUsage, usage map[string]any) {
	if isClaudeUsageMap(usage) {
		applyClaudeUsage(dst, usage)
		return
	}
	applyOpenAIUsage(dst, usage)
}

// applyUsageFromResponseMap extracts usage or usageMetadata from an upstream
// response object.
func applyUsageFromResponseMap(dst *TokenUsage, result map[string]any) {
	if dst == nil || result == nil {
		return
	}
	if usage, ok := result["usage"].(map[string]any); ok {
		applyGenericUsage(dst, usage)
	}
	if usage, ok := result["usageMetadata"].(map[string]any); ok {
		applyGeminiUsage(dst, usage)
	}
}

func totalTokensFor(u *TokenUsage) int {
	if u == nil {
		return 0
	}
	if u.TotalTokens > 0 {
		return u.TotalTokens
	}
	return u.InputTokens + u.OutputTokens
}

func claudeRawInput(u *TokenUsage) int {
	if u == nil {
		return 0
	}
	raw := u.InputTokens - u.CacheReadTokens - u.CacheCreationTokens
	if raw < 0 {
		raw = 0
	}
	return raw
}

func claudeUsageMap(u *TokenUsage) map[string]any {
	usage := map[string]any{
		"input_tokens":  claudeRawInput(u),
		"output_tokens": u.OutputTokens,
	}
	if u.CacheReadTokens > 0 {
		usage["cache_read_input_tokens"] = u.CacheReadTokens
	}
	if u.CacheCreationTokens > 0 {
		usage["cache_creation_input_tokens"] = u.CacheCreationTokens
	}
	if u.CacheCreation5MTokens > 0 {
		usage["claude_cache_creation_5_m_tokens"] = u.CacheCreation5MTokens
	}
	if u.CacheCreation1HTokens > 0 {
		usage["claude_cache_creation_1_h_tokens"] = u.CacheCreation1HTokens
	}
	return usage
}

func openAIUsageMap(u *TokenUsage) map[string]any {
	usage := map[string]any{
		"prompt_tokens":     u.InputTokens,
		"completion_tokens": u.OutputTokens,
		"total_tokens":      totalTokensFor(u),
	}
	inputDetails := map[string]any{}
	if u.CacheReadTokens > 0 {
		inputDetails["cached_tokens"] = u.CacheReadTokens
	}
	if u.InputAudioTokens > 0 {
		inputDetails["audio_tokens"] = u.InputAudioTokens
	}
	if u.InputImageTokens > 0 {
		inputDetails["image_tokens"] = u.InputImageTokens
	}
	if u.InputTextTokens > 0 {
		inputDetails["text_tokens"] = u.InputTextTokens
	}
	if len(inputDetails) > 0 {
		usage["prompt_tokens_details"] = inputDetails
	}
	outputDetails := map[string]any{}
	if u.ReasoningTokens > 0 {
		outputDetails["reasoning_tokens"] = u.ReasoningTokens
	}
	if u.OutputAudioTokens > 0 {
		outputDetails["audio_tokens"] = u.OutputAudioTokens
	}
	if u.OutputTextTokens > 0 {
		outputDetails["text_tokens"] = u.OutputTextTokens
	}
	if u.AcceptedPredictionTokens > 0 {
		outputDetails["accepted_prediction_tokens"] = u.AcceptedPredictionTokens
	}
	if u.RejectedPredictionTokens > 0 {
		outputDetails["rejected_prediction_tokens"] = u.RejectedPredictionTokens
	}
	if len(outputDetails) > 0 {
		usage["completion_tokens_details"] = outputDetails
	}
	return usage
}

func geminiModalityDetailsList(details map[string]int) []any {
	if len(details) == 0 {
		return nil
	}
	keys := make([]string, 0, len(details))
	for k := range details {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	list := make([]any, 0, len(keys))
	for _, k := range keys {
		list = append(list, map[string]any{
			"modality":   k,
			"tokenCount": details[k],
		})
	}
	return list
}

func geminiUsageMetadataMap(u *TokenUsage) map[string]any {
	candidates := u.OutputTokens - u.ReasoningTokens
	if candidates < 0 {
		candidates = 0
	}
	meta := map[string]any{
		"promptTokenCount":     u.InputTokens,
		"candidatesTokenCount": candidates,
		"totalTokenCount":      totalTokensFor(u),
	}
	if u.ReasoningTokens > 0 {
		meta["thoughtsTokenCount"] = u.ReasoningTokens
	}
	if u.CacheReadTokens > 0 {
		meta["cachedContentTokenCount"] = u.CacheReadTokens
	}
	if u.ToolUsePromptTokens > 0 {
		meta["toolUsePromptTokenCount"] = u.ToolUsePromptTokens
	}
	if list := geminiModalityDetailsList(u.CacheTokensDetails); len(list) > 0 {
		meta["cacheTokensDetails"] = list
	}
	if list := geminiModalityDetailsList(u.ThoughtsTokensDetails); len(list) > 0 {
		meta["thoughtsTokensDetails"] = list
	}
	return meta
}

func responsesUsageMap(u *TokenUsage) map[string]any {
	usage := map[string]any{
		"input_tokens":  u.InputTokens,
		"output_tokens": u.OutputTokens,
		"total_tokens":  totalTokensFor(u),
	}
	inputDetails := map[string]any{}
	if u.CacheReadTokens > 0 {
		inputDetails["cached_tokens"] = u.CacheReadTokens
	}
	if u.InputAudioTokens > 0 {
		inputDetails["audio_tokens"] = u.InputAudioTokens
	}
	if u.InputImageTokens > 0 {
		inputDetails["image_tokens"] = u.InputImageTokens
	}
	if u.InputTextTokens > 0 {
		inputDetails["text_tokens"] = u.InputTextTokens
	}
	if len(inputDetails) > 0 {
		usage["input_tokens_details"] = inputDetails
	}
	outputDetails := map[string]any{}
	if u.ReasoningTokens > 0 {
		outputDetails["reasoning_tokens"] = u.ReasoningTokens
	}
	if u.OutputAudioTokens > 0 {
		outputDetails["audio_tokens"] = u.OutputAudioTokens
	}
	if u.OutputTextTokens > 0 {
		outputDetails["text_tokens"] = u.OutputTextTokens
	}
	if u.AcceptedPredictionTokens > 0 {
		outputDetails["accepted_prediction_tokens"] = u.AcceptedPredictionTokens
	}
	if u.RejectedPredictionTokens > 0 {
		outputDetails["rejected_prediction_tokens"] = u.RejectedPredictionTokens
	}
	if len(outputDetails) > 0 {
		usage["output_tokens_details"] = outputDetails
	}
	return usage
}

// responsesUsageFromTokenUsage builds the typed Responses usage object used by
// response converters, preserving fine-grained details.
func responsesUsageFromTokenUsage(u *TokenUsage) *dto.ResponsesUsage {
	if u == nil {
		return nil
	}
	ru := &dto.ResponsesUsage{
		InputTokens:  u.InputTokens,
		OutputTokens: u.OutputTokens,
		TotalTokens:  totalTokensFor(u),
	}
	in := &dto.ResponsesTokenDetails{
		CachedTokens: u.CacheReadTokens,
		TextTokens:   u.InputTextTokens,
		ImageTokens:  u.InputImageTokens,
		AudioTokens:  u.InputAudioTokens,
	}
	if *in != (dto.ResponsesTokenDetails{}) {
		ru.InputTokensDetails = in
	}
	out := &dto.ResponsesTokenDetails{
		ReasoningTokens:          u.ReasoningTokens,
		TextTokens:               u.OutputTextTokens,
		AudioTokens:              u.OutputAudioTokens,
		AcceptedPredictionTokens: u.AcceptedPredictionTokens,
		RejectedPredictionTokens: u.RejectedPredictionTokens,
	}
	if *out != (dto.ResponsesTokenDetails{}) {
		ru.OutputTokensDetails = out
	}
	return ru
}

func claudeMessageUsage(u *TokenUsage) MessageUsage {
	return MessageUsage{
		InputTokens:                 claudeRawInput(u),
		CacheCreationInputTokens:    u.CacheCreationTokens,
		CacheReadInputTokens:        u.CacheReadTokens,
		OutputTokens:                u.OutputTokens,
		ClaudeCacheCreation5MTokens: u.CacheCreation5MTokens,
		ClaudeCacheCreation1HTokens: u.CacheCreation1HTokens,
	}
}

func claudeMessageDeltaUsage(u *TokenUsage) MessageDeltaUsage {
	return MessageDeltaUsage{
		InputTokens:                 claudeRawInput(u),
		CacheCreationInputTokens:    u.CacheCreationTokens,
		CacheReadInputTokens:        u.CacheReadTokens,
		OutputTokens:                u.OutputTokens,
		ClaudeCacheCreation5MTokens: u.CacheCreation5MTokens,
		ClaudeCacheCreation1HTokens: u.CacheCreation1HTokens,
	}
}

func resetTokenUsage(u *TokenUsage) {
	if u != nil {
		*u = TokenUsage{}
	}
}

// recordChannelStats records channel stats using the normalized token usage.
func recordChannelStats(info *RelayInfo, model string) {
	if info == nil {
		return
	}
	if model == "" {
		model = info.OriginModel
	}
	channel.RecordUsage(info.ClientAPIKeyName, model, channel.UsageStats{
		InputTokens:              info.InputTokens,
		OutputTokens:             info.OutputTokens,
		CacheReadTokens:          info.CacheReadTokens,
		CacheCreationTokens:      info.CacheCreationTokens,
		CacheCreation5MTokens:    info.CacheCreation5MTokens,
		CacheCreation1HTokens:    info.CacheCreation1HTokens,
		ReasoningTokens:          info.ReasoningTokens,
		InputAudioTokens:         info.InputAudioTokens,
		InputImageTokens:         info.InputImageTokens,
		InputTextTokens:          info.InputTextTokens,
		OutputAudioTokens:        info.OutputAudioTokens,
		OutputTextTokens:         info.OutputTextTokens,
		AcceptedPredictionTokens: info.AcceptedPredictionTokens,
		RejectedPredictionTokens: info.RejectedPredictionTokens,
		ToolUsePromptTokens:      info.ToolUsePromptTokens,
		CacheTokensByModality:    info.CacheTokensDetails,
		ThoughtsTokensByModality: info.ThoughtsTokensDetails,
	})
}
