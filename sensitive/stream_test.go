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
