package sensitive

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/llm-proxy/config"
)

// feedChunks feeds data split at arbitrary boundaries and returns all output.
func feedChunks(proc *ResponseProcessor, data []byte, chunkSize int) string {
	var out strings.Builder
	for i := 0; i < len(data); i += chunkSize {
		end := i + chunkSize
		if end > len(data) {
			end = len(data)
		}
		out.Write(proc.Feed(data[i:end]))
	}
	out.Write(proc.Flush())
	return out.String()
}

func TestRawStreamCrossChunkWindow(t *testing.T) {
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Limits.StreamWindowBytes = 16
	})
	sess := eng.NewSession()
	tok, err := sess.Vault.TokenFor(EntityEmail, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	input := "prefix password=Sup3rSecret! mail bob@example.com then " + tok + " end"
	proc := sess.NewResponseProcessor(false)
	// Feed one byte at a time so every span and token crosses chunk boundaries.
	got := feedChunks(proc, []byte(input), 1)
	want := "prefix password=[REDACTED_PASSWORD] mail [REDACTED_EMAIL] then alice@example.com end"
	if got != want {
		t.Fatalf("cross-chunk output mismatch:\n got: %q\nwant: %q", got, want)
	}
}

func TestRawStreamRestoreOnlySplitToken(t *testing.T) {
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Request.FilterResponse = bp(false)
	})
	sess := eng.NewSession()
	tok, err := sess.Vault.TokenFor(EntityPassword, "hunter2")
	if err != nil {
		t.Fatal(err)
	}
	input := "hello " + tok + " world"
	proc := sess.NewResponseProcessor(false)
	got := feedChunks(proc, []byte(input), 3)
	want := "hello hunter2 world"
	if got != want {
		t.Fatalf("restore-only mismatch: got %q want %q", got, want)
	}
}

func TestResponsesFilterDisabledKeepsTokens(t *testing.T) {
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Request.RestoreResponse = bp(false)
		c.Request.FilterResponse = bp(false)
	})
	sess := eng.NewSession()
	if proc := sess.NewResponseProcessor(false); proc != nil {
		t.Fatal("processor should be nil when response processing is disabled")
	}
}

func TestSSEOpenAIStreamCrossChunk(t *testing.T) {
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Limits.StreamWindowBytes = 16
	})
	sess := eng.NewSession()
	tok, err := sess.Vault.TokenFor(EntityEmail, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	// Split the token and a new email across SSE events and across writes.
	mid := len(tok) / 2
	events := []string{
		`{"id":"1","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"content":"Hello "}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"content":"` + tok[:mid] + `"}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"content":"` + tok[mid:] + `"}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"content":" contact bo"}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"content":"b@example.com now"}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`[DONE]`,
	}
	var raw strings.Builder
	for _, ev := range events {
		raw.WriteString("data: " + ev + "\n\n")
	}
	proc := sess.NewResponseProcessor(true)
	// Feed in small chunks that split SSE framing as well.
	got := feedChunks(proc, []byte(raw.String()), 7)

	var content strings.Builder
	var sawFinish, sawDone bool
	blocks := strings.Split(strings.TrimSpace(got), "\n\n")
	for i, block := range blocks {
		dataIdx := strings.Index(block, "data: ")
		if dataIdx < 0 {
			continue
		}
		payload := strings.TrimSpace(block[dataIdx+len("data: "):])
		if payload == "[DONE]" {
			if sawDone {
				t.Fatalf("duplicate [DONE]")
			}
			sawDone = true
			if i != len(blocks)-1 {
				t.Fatalf("[DONE] is not the last event: %q", got)
			}
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			t.Fatalf("invalid SSE JSON %q: %v", payload, err)
		}
		choices, _ := obj["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		ch := choices[0].(map[string]any)
		if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
			sawFinish = true
		}
		if delta, ok := ch["delta"].(map[string]any); ok {
			if c, ok := delta["content"].(string); ok {
				if sawFinish {
					t.Fatalf("content after finish_reason: %q", got)
				}
				content.WriteString(c)
			}
		}
	}
	if !sawFinish || !sawDone {
		t.Fatalf("missing finish/DONE markers: %q", got)
	}
	want := "Hello alice@example.com contact [REDACTED_EMAIL] now"
	if content.String() != want {
		t.Fatalf("SSE content mismatch:\n got: %q\nwant: %q\nraw: %s", content.String(), want, got)
	}
}

func TestSSEOpenAIFinishChunkWithTokenTail(t *testing.T) {
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Limits.StreamWindowBytes = 64
	})
	sess := eng.NewSession()
	tok, err := sess.Vault.TokenFor("CUSTOM_CORP_TOKEN", "corp_EF901234")
	if err != nil {
		t.Fatal(err)
	}
	if tok != "[REDACTED_CUSTOM_CORP_TOKEN_1]" {
		t.Fatalf("unexpected custom token: %s", tok)
	}
	// Some providers attach the final fragment of a split token to the same
	// SSE chunk that carries finish_reason.
	events := []string{
		`{"id":"1","choices":[{"index":0,"delta":{"content":"token=[REDACTED_CUSTOM_CORP"}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"content":"_TOKEN_1"}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"content":"]"},"finish_reason":"stop"}]}`,
		`[DONE]`,
	}
	var raw strings.Builder
	for _, ev := range events {
		raw.WriteString("data: " + ev + "\n\n")
	}
	proc := sess.NewResponseProcessor(true)
	got := feedChunks(proc, []byte(raw.String()), 11)
	var content strings.Builder
	for _, block := range strings.Split(strings.TrimSpace(got), "\n\n") {
		idx := strings.Index(block, "data: ")
		if idx < 0 {
			continue
		}
		payload := strings.TrimSpace(block[idx+len("data: "):])
		if payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			t.Fatalf("invalid SSE JSON %q: %v", payload, err)
		}
		choices, _ := obj["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		if delta, ok := choices[0].(map[string]any)["delta"].(map[string]any); ok {
			if c, ok := delta["content"].(string); ok {
				content.WriteString(c)
			}
		}
	}
	if content.String() != "token=corp_EF901234" {
		t.Fatalf("finish-chunk token restore failed: got %q raw %s", content.String(), got)
	}
}

func TestSSEClaudeStreamCrossChunk(t *testing.T) {
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Limits.StreamWindowBytes = 16
	})
	sess := eng.NewSession()
	tok, err := sess.Vault.TokenFor(EntityPassword, "s3cretPass")
	if err != nil {
		t.Fatal(err)
	}
	mid := len(tok) / 2
	events := []string{
		"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"key is ` + tok[:mid] + `"}}`,
		"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + tok[mid:] + ` and mail a@b"}}`,
		"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":".com"}}`,
		"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}`,
		"event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`,
		"event: message_stop\ndata: " + `{"type":"message_stop"}`,
	}
	var raw strings.Builder
	for _, ev := range events {
		raw.WriteString(ev + "\n\n")
	}
	proc := sess.NewResponseProcessor(true)
	got := feedChunks(proc, []byte(raw.String()), 5)
	var text strings.Builder
	var sawMessageStop, sawBlockStop bool
	for _, block := range strings.Split(strings.TrimSpace(got), "\n\n") {
		dataIdx := strings.Index(block, "data: ")
		if dataIdx < 0 {
			continue
		}
		payload := strings.TrimSpace(block[dataIdx+len("data: "):])
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			t.Fatalf("invalid Claude SSE JSON %q: %v", payload, err)
		}
		typ, _ := obj["type"].(string)
		if typ == "content_block_delta" {
			if sawBlockStop {
				t.Fatalf("content delta emitted after content_block_stop: %s", got)
			}
			if delta, ok := obj["delta"].(map[string]any); ok {
				if t, ok := delta["text"].(string); ok {
					text.WriteString(t)
				}
			}
		}
		if typ == "content_block_stop" {
			sawBlockStop = true
		}
		if typ == "message_stop" {
			sawMessageStop = true
		}
	}
	if !sawMessageStop {
		t.Fatalf("missing message_stop: %s", got)
	}
	want := "key is s3cretPass and mail [REDACTED_EMAIL]"
	if text.String() != want {
		t.Fatalf("Claude SSE mismatch:\n got: %q\nwant: %q\nraw: %s", text.String(), want, got)
	}
}

func TestSSEResponsesStreamCrossChunk(t *testing.T) {
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Limits.StreamWindowBytes = 16
	})
	sess := eng.NewSession()
	tok, err := sess.Vault.TokenFor(EntitySecret, "my-secret-value")
	if err != nil {
		t.Fatal(err)
	}
	mid := len(tok) / 2
	events := []string{
		`{"type":"response.output_text.delta","item_id":"i1","output_index":0,"content_index":0,"delta":"` + tok[:mid] + `"}`,
		`{"type":"response.output_text.delta","item_id":"i1","output_index":0,"content_index":0,"delta":"` + tok[mid:] + `"}`,
		`{"type":"response.completed","response":{"output":[{"content":[{"text":"` + tok + `"}]}]}}`,
	}
	var raw strings.Builder
	for _, ev := range events {
		raw.WriteString("data: " + ev + "\n\n")
	}
	proc := sess.NewResponseProcessor(true)
	got := feedChunks(proc, []byte(raw.String()), 9)
	var deltaText, snapshotText strings.Builder
	for _, block := range strings.Split(strings.TrimSpace(got), "\n\n") {
		dataIdx := strings.Index(block, "data: ")
		if dataIdx < 0 {
			continue
		}
		payload := strings.TrimSpace(block[dataIdx+len("data: "):])
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			t.Fatalf("invalid Responses SSE JSON %q: %v", payload, err)
		}
		if d, ok := obj["delta"].(string); ok {
			deltaText.WriteString(d)
		}
		if obj["type"] == "response.completed" {
			resp := obj["response"].(map[string]any)
			out := resp["output"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
			snapshotText.WriteString(out["text"].(string))
		}
	}
	if deltaText.String() != "my-secret-value" {
		t.Fatalf("delta restore failed: %q", deltaText.String())
	}
	if snapshotText.String() != "my-secret-value" {
		t.Fatalf("snapshot restore failed: %q", snapshotText.String())
	}
}

func TestRawJSONResponsePreservesNumbersAndStructure(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	tok, err := sess.Vault.TokenFor(EntityEmail, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	body := `{"id":13812345678,"object":"x","choices":[{"index":0,"message":{"content":"` + tok + ` and bob@example.com"}}],"usage":{"prompt_tokens":13812345678}}`
	proc := sess.NewResponseProcessor(false)
	got := string(append(proc.Feed([]byte(body)), proc.Flush()...))
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("filtered JSON is invalid: %v\n%s", err, got)
	}
	if parsed["id"] != float64(13812345678) {
		t.Fatalf("numeric id changed: %v", parsed["id"])
	}
	usage := parsed["usage"].(map[string]any)
	if usage["prompt_tokens"] != float64(13812345678) {
		t.Fatalf("numeric usage changed: %v", usage["prompt_tokens"])
	}
	content := parsed["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	if !strings.Contains(content, "alice@example.com") {
		t.Fatalf("token not restored: %s", content)
	}
	if strings.Contains(content, "bob@example.com") || !strings.Contains(content, "[REDACTED_EMAIL]") {
		t.Fatalf("new PII not filtered: %s", content)
	}
}

func TestTextPipelineCrossChunkPasswordContext(t *testing.T) {
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Limits.StreamWindowBytes = 16
	})
	sess := eng.NewSession()
	pipe := newTextPipeline(eng, nil, sess, true, false, 16)
	input := "prefix password=Sup3rSecret! and a@b.com end"
	var out strings.Builder
	for i := 0; i < len(input); i++ {
		out.Write(pipe.Feed([]byte{input[i]}))
	}
	out.Write(pipe.Flush())
	want := "prefix password=[REDACTED_PASSWORD] and [REDACTED_EMAIL] end"
	if out.String() != want {
		t.Fatalf("pipeline mismatch:\n got: %q\nwant: %q", out.String(), want)
	}
}

func ssePayloads(raw string) []string {
	var payloads []string
	for _, block := range strings.Split(raw, "\n\n") {
		var dataLines []string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "data: ") {
				dataLines = append(dataLines, strings.TrimPrefix(line, "data: "))
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimPrefix(line, "data:"))
			}
		}
		if len(dataLines) > 0 {
			payloads = append(payloads, strings.Join(dataLines, "\n"))
		}
	}
	return payloads
}

func sseRaw(events []string) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString("data: ")
		b.WriteString(ev)
		b.WriteString("\n\n")
	}
	return b.String()
}

func TestSSEGeminiFunctionCallArgsRedacted(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	events := []string{
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"email":"new@example.com","phone":13812345678,"note":"ok"}}}]}}]}`,
		`{"candidates":[{"content":{"parts":[{"text":"done"}]},"finishReason":"STOP"}]}`,
	}
	proc := sess.NewResponseProcessor(true)
	got := feedChunks(proc, []byte(sseRaw(events)), 11)
	for _, leak := range []string{"new@example.com", "13812345678"} {
		if strings.Contains(got, leak) {
			t.Fatalf("Gemini functionCall args leaked %q: %s", leak, got)
		}
	}
	sawArgs := false
	for _, payload := range ssePayloads(got) {
		if payload == "[DONE]" {
			continue
		}
		var root map[string]any
		if err := json.Unmarshal([]byte(payload), &root); err != nil {
			t.Fatalf("output SSE payload invalid JSON: %v: %s", err, payload)
		}
		cands, _ := root["candidates"].([]any)
		if len(cands) == 0 {
			continue
		}
		cand, _ := cands[0].(map[string]any)
		content, _ := cand["content"].(map[string]any)
		parts, _ := content["parts"].([]any)
		if len(parts) == 0 {
			continue
		}
		part, _ := parts[0].(map[string]any)
		fc, _ := part["functionCall"].(map[string]any)
		if fc == nil {
			continue
		}
		args, _ := fc["args"].(map[string]any)
		if args["email"] == "[REDACTED_EMAIL]" && args["phone"] == "[REDACTED_PHONE]" &&
			args["note"] == "ok" && fc["name"] == "lookup" {
			sawArgs = true
		}
	}
	if !sawArgs {
		t.Fatalf("Gemini functionCall args not redacted in output: %s", got)
	}
}

func TestSSEOpenAIAudioTranscriptSplitChunks(t *testing.T) {
	eng := newTestEngine(t, func(c *config.SensitiveFilterConfig) {
		c.Limits.StreamWindowBytes = 16
	})
	sess := eng.NewSession()
	events := []string{
		`{"id":"1","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"audio":{"data":"YWxpY2VAZXhhbXBsZS5jb20=","transcript":"contact new@"}}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"audio":{"transcript":"example.com now"}}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	}
	proc := sess.NewResponseProcessor(true)
	got := feedChunks(proc, []byte(sseRaw(events)), 9)
	if strings.Contains(got, "new@example.com") {
		t.Fatalf("audio transcript leaked email: %s", got)
	}
	var transcript strings.Builder
	var audioData string
	for _, payload := range ssePayloads(got) {
		if payload == "[DONE]" {
			continue
		}
		var root map[string]any
		if err := json.Unmarshal([]byte(payload), &root); err != nil {
			t.Fatalf("output SSE payload invalid JSON: %v: %s", err, payload)
		}
		choices, _ := root["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		audio, _ := delta["audio"].(map[string]any)
		if audio == nil {
			continue
		}
		if s, ok := audio["transcript"].(string); ok {
			transcript.WriteString(s)
		}
		if d, ok := audio["data"].(string); ok && d != "" {
			audioData = d
		}
	}
	if audioData != "YWxpY2VAZXhhbXBsZS5jb20=" {
		t.Fatalf("audio data should be untouched, got %q", audioData)
	}
	if transcript.String() != "contact [REDACTED_EMAIL] now" {
		t.Fatalf("unexpected transcript filtering: %q", transcript.String())
	}
}

func TestSSEOpenAIToolArgumentsPreserveJSON(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	events := []string{
		`{"id":"1","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"phone\":138"}}]}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"12345678,\"email\":\"new@example.com\"}"}}]}}]}`,
		`{"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	}
	proc := sess.NewResponseProcessor(true)
	got := feedChunks(proc, []byte(sseRaw(events)), 13)
	for _, leak := range []string{"13812345678", "new@example.com"} {
		if strings.Contains(got, leak) {
			t.Fatalf("stream arguments leaked %q: %s", leak, got)
		}
	}
	var argsJSON strings.Builder
	for _, payload := range ssePayloads(got) {
		if payload == "[DONE]" {
			continue
		}
		var root map[string]any
		if err := json.Unmarshal([]byte(payload), &root); err != nil {
			t.Fatalf("output SSE payload invalid JSON: %v: %s", err, payload)
		}
		choices, _ := root["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		tcs, _ := delta["tool_calls"].([]any)
		for _, tc := range tcs {
			tcm, _ := tc.(map[string]any)
			fn, _ := tcm["function"].(map[string]any)
			if s, ok := fn["arguments"].(string); ok {
				argsJSON.WriteString(s)
			}
		}
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(argsJSON.String()), &args); err != nil {
		t.Fatalf("stream tool arguments invalid JSON: %v: %q", err, argsJSON.String())
	}
	if args["phone"] != "[REDACTED_PHONE]" || args["email"] != "[REDACTED_EMAIL]" {
		t.Fatalf("unexpected filtered stream arguments: %#v", args)
	}
}

func TestSSEClaudePartialJSONPreserveJSON(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"m","usage":{"input_tokens":1,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"phone\":138"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"12345678,\"email\":\"new@example.com\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`,
		`{"type":"message_stop"}`,
	}
	proc := sess.NewResponseProcessor(true)
	got := feedChunks(proc, []byte(sseRaw(events)), 17)
	for _, leak := range []string{"13812345678", "new@example.com"} {
		if strings.Contains(got, leak) {
			t.Fatalf("Claude partial_json leaked %q: %s", leak, got)
		}
	}
	var partial strings.Builder
	for _, payload := range ssePayloads(got) {
		var root map[string]any
		if err := json.Unmarshal([]byte(payload), &root); err != nil {
			t.Fatalf("output SSE payload invalid JSON: %v: %s", err, payload)
		}
		delta, _ := root["delta"].(map[string]any)
		if s, ok := delta["partial_json"].(string); ok {
			partial.WriteString(s)
		}
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(partial.String()), &args); err != nil {
		t.Fatalf("Claude partial_json became invalid JSON: %v: %q", err, partial.String())
	}
	if args["phone"] != "[REDACTED_PHONE]" || args["email"] != "[REDACTED_EMAIL]" {
		t.Fatalf("unexpected filtered Claude partial_json: %#v", args)
	}
}

func TestSSEResponsesFunctionCallArgumentsPreserveJSON(t *testing.T) {
	eng := newTestEngine(t, nil)
	sess := eng.NewSession()
	events := []string{
		`{"type":"response.created","response":{"id":"resp_1"}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"phone\":138"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"12345678,\"email\":\"new@example.com\"}"}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"phone\":13812345678,\"email\":\"new@example.com\"}"}`,
		`{"type":"response.completed","response":{"id":"resp_1"}}`,
	}
	proc := sess.NewResponseProcessor(true)
	got := feedChunks(proc, []byte(sseRaw(events)), 19)
	for _, leak := range []string{"13812345678", "new@example.com"} {
		if strings.Contains(got, leak) {
			t.Fatalf("Responses function_call arguments leaked %q: %s", leak, got)
		}
	}
	var deltas, doneArgs strings.Builder
	sawDone := false
	for _, payload := range ssePayloads(got) {
		var root map[string]any
		if err := json.Unmarshal([]byte(payload), &root); err != nil {
			t.Fatalf("output SSE payload invalid JSON: %v: %s", err, payload)
		}
		if s, ok := root["delta"].(string); ok {
			deltas.WriteString(s)
		}
		if s, ok := root["arguments"].(string); ok && root["type"] == "response.function_call_arguments.done" {
			doneArgs.WriteString(s)
			sawDone = true
		}
	}
	if !sawDone {
		t.Fatalf("done event missing: %s", got)
	}
	for name, raw := range map[string]string{"delta": deltas.String(), "done": doneArgs.String()} {
		var args map[string]any
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatalf("Responses %s arguments invalid JSON: %v: %q", name, err, raw)
		}
		if args["phone"] != "[REDACTED_PHONE]" || args["email"] != "[REDACTED_EMAIL]" {
			t.Fatalf("unexpected filtered Responses %s arguments: %#v", name, args)
		}
	}
}
