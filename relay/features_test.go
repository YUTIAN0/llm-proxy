package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/metrics"
	"github.com/llm-proxy/service"
)

func setupFeatureRouter(t *testing.T, cfg *config.Config) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	channel.StopHealthChecker()
	channel.Init(cfg)
	channel.ResetRateLimitState()
	SetConfig(cfg)
	service.InitTokenEncoders()
	channelCircuitBreakers = sync.Map{}
	t.Cleanup(func() {
		channel.ResetRateLimitState()
		channel.StopHealthChecker()
		channel.Init(&config.Config{})
		SetConfig(nil)
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	router.POST("/v1beta/*path", RelayHandler)
	return router
}

func doFeatureRequest(router *gin.Engine, method, path, body, apiKey string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func openAIChatResponse(content string) string {
	return fmt.Sprintf(`{"id":"chatcmpl-x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`, content)
}

func TestFeature_RequestContextCancellation(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	stop := make(chan struct{})
	var startedOnce, canceledOnce sync.Once
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		startedOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
			canceledOnce.Do(func() { close(canceled) })
		case <-stop:
		}
	}))
	defer stub.Close()
	defer close(stop)

	cfg := &config.Config{
		DefaultChannel: "a",
		Channels:       []config.ChannelConfig{{Name: "a", BaseURL: stub.URL, Format: "openai", Models: []string{"m"}}},
	}
	router := setupFeatureRouter(t, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		router.ServeHTTP(w, req)
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after client context cancellation")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request context was not canceled")
	}
	if w.Body.Len() != 0 {
		t.Errorf("expected no error body after cancellation, got %q", w.Body.String())
	}
}

func TestFeature_RetryFailoverAndBackoff(t *testing.T) {
	var primaryHits, secondaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"busy"}`))
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatResponse("from-secondary")))
	}))
	defer secondary.Close()

	respect := false
	cfg := &config.Config{
		DefaultChannel: "primary",
		Channels: []config.ChannelConfig{
			{Name: "primary", BaseURL: primary.URL, Format: "openai", Models: []string{"m"}},
			{Name: "secondary", BaseURL: secondary.URL, Format: "openai", Models: []string{"m"}},
		},
		Retry: config.RetryConfig{
			Enabled:           true,
			MaxAttempts:       2,
			StatusCodes:       []int{503},
			InitialBackoff:    "1ms",
			MaxBackoff:        "5ms",
			Multiplier:        2,
			Jitter:            0,
			RespectRetryAfter: &respect,
		},
		Routing: config.RoutingConfig{Strategy: "priority"},
	}
	router := setupFeatureRouter(t, cfg)
	w := doFeatureRequest(router, "POST", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected failover 200, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "from-secondary") {
		t.Errorf("expected secondary response, got %s", w.Body.String())
	}
	if primaryHits.Load() != 1 || secondaryHits.Load() != 1 {
		t.Errorf("expected 1 hit each, got primary=%d secondary=%d", primaryHits.Load(), secondaryHits.Load())
	}

	// Exponential delay and Retry-After parsing.
	p := retryPolicy{initialBackoff: 100 * time.Millisecond, maxBackoff: 250 * time.Millisecond, multiplier: 2, jitter: 0, respectRetryAfter: true}
	if d := p.delay(0, 0); d != 100*time.Millisecond {
		t.Errorf("attempt 0 delay = %v", d)
	}
	if d := p.delay(1, 0); d != 200*time.Millisecond {
		t.Errorf("attempt 1 delay = %v", d)
	}
	if d := p.delay(5, 0); d != 250*time.Millisecond {
		t.Errorf("capped delay = %v", d)
	}
	if d := p.delay(0, 1500*time.Millisecond); d != 1500*time.Millisecond {
		t.Errorf("Retry-After should win, got %v", d)
	}
	now := time.Now()
	if d := parseRetryAfter("2", now); d != 2*time.Second {
		t.Errorf("integer Retry-After parsed as %v", d)
	}
	date := now.Add(3 * time.Second).UTC().Format(http.TimeFormat)
	if d := parseRetryAfter(date, now); d < 2*time.Second || d > 4*time.Second {
		t.Errorf("date Retry-After parsed as %v", d)
	}
}

func TestFeature_LoadBalancingRoundRobin(t *testing.T) {
	var aHits, bHits atomic.Int32
	stub := func(counter *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(openAIChatResponse("ok")))
		}))
	}
	sa, sb := stub(&aHits), stub(&bHits)
	defer sa.Close()
	defer sb.Close()

	cfg := &config.Config{
		DefaultChannel: "a",
		Channels: []config.ChannelConfig{
			{Name: "a", BaseURL: sa.URL, Format: "openai", Models: []string{"m"}},
			{Name: "b", BaseURL: sb.URL, Format: "openai", Models: []string{"m"}},
		},
		Routing: config.RoutingConfig{Strategy: "round_robin"},
	}
	router := setupFeatureRouter(t, cfg)
	for i := 0; i < 4; i++ {
		w := doFeatureRequest(router, "POST", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, "")
		if w.Code != http.StatusOK {
			t.Fatalf("request %d failed: %d %s", i, w.Code, w.Body.String())
		}
	}
	if aHits.Load() != 2 || bHits.Load() != 2 {
		t.Errorf("expected round-robin 2/2, got a=%d b=%d", aHits.Load(), bHits.Load())
	}
}

func TestFeature_ChannelMaxConcurrency(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatResponse("ok")))
	}))
	defer stub.Close()

	cfg := &config.Config{
		DefaultChannel: "a",
		Channels:       []config.ChannelConfig{{Name: "a", BaseURL: stub.URL, Format: "openai", Models: []string{"m"}, MaxConcurrent: 1}},
	}
	router := setupFeatureRouter(t, cfg)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- doFeatureRequest(router, "POST", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, "")
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first request never reached upstream")
	}
	w2 := doFeatureRequest(router, "POST", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, "")
	if w2.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503 for max concurrency, got %d: %s", w2.Code, w2.Body.String())
	}
	close(release)
	w1 := <-done
	if w1.Code != http.StatusOK {
		t.Errorf("first request expected 200, got %d: %s", w1.Code, w1.Body.String())
	}
}

func TestFeature_APIKeyRateLimitIntegration(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatResponse("ok")))
	}))
	defer stub.Close()

	t.Run("rpm", func(t *testing.T) {
		cfg := &config.Config{
			DefaultChannel: "a",
			Channels:       []config.ChannelConfig{{Name: "a", BaseURL: stub.URL, Format: "openai", Models: []string{"m"}}},
			APIKeys:        []config.APIKeyConfig{{Key: "sk-rpm", Name: "rpm-user", RPM: 1}},
		}
		router := setupFeatureRouter(t, cfg)
		body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
		if w := doFeatureRequest(router, "POST", "/v1/chat/completions", body, "sk-rpm"); w.Code != http.StatusOK {
			t.Fatalf("first request expected 200, got %d: %s", w.Code, w.Body.String())
		}
		w := doFeatureRequest(router, "POST", "/v1/chat/completions", body, "sk-rpm")
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("second request expected 429, got %d: %s", w.Code, w.Body.String())
		}
		if w.Header().Get("Retry-After") == "" {
			t.Error("expected Retry-After header")
		}
		var payload map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("invalid error JSON: %v", err)
		}
		errObj, _ := payload["error"].(map[string]any)
		if errObj["type"] != "rate_limit_error" {
			t.Errorf("unexpected error payload: %v", payload)
		}
	})

	t.Run("tpm", func(t *testing.T) {
		cfg := &config.Config{
			DefaultChannel: "a",
			Channels:       []config.ChannelConfig{{Name: "a", BaseURL: stub.URL, Format: "openai", Models: []string{"m"}}},
			APIKeys:        []config.APIKeyConfig{{Key: "sk-tpm", Name: "tpm-user", TPM: 4}},
		}
		router := setupFeatureRouter(t, cfg)
		body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
		if w := doFeatureRequest(router, "POST", "/v1/chat/completions", body, "sk-tpm"); w.Code != http.StatusOK {
			t.Fatalf("first request expected 200, got %d: %s", w.Code, w.Body.String())
		}
		w := doFeatureRequest(router, "POST", "/v1/chat/completions", body, "sk-tpm")
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("second request expected 429 after 4 tokens, got %d: %s", w.Code, w.Body.String())
		}
	})
}

func TestFeature_NonChatPassthroughJSONAndMultipart(t *testing.T) {
	var mu sync.Mutex
	var seenPath string
	var seenAuth string
	var seenJSON map[string]any
	var seenMultipartModel string
	var seenMultipartFile string

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenPath = r.URL.Path
		seenAuth = r.Header.Get("Authorization")
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/embeddings":
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			seenJSON = req
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"model":"real-embed","usage":{"prompt_tokens":5,"total_tokens":5}}`))
		case "/v1/audio/transcriptions":
			reader, _ := r.MultipartReader()
			if reader == nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for {
				part, err := reader.NextPart()
				if err != nil {
					break
				}
				data, _ := io.ReadAll(part)
				mu.Lock()
				if part.FormName() == "model" {
					seenMultipartModel = string(data)
				}
				if part.FormName() == "file" {
					seenMultipartFile = string(data)
				}
				mu.Unlock()
				part.Close()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"ok","usage":{"input_tokens":2,"output_tokens":1}}`))
		case "/v1/audio/speech":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("MP3DATA"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer stub.Close()

	cfg := &config.Config{
		DefaultChannel: "a",
		Channels:       []config.ChannelConfig{{Name: "a", BaseURL: stub.URL, APIKey: "up-key", Format: "openai", Models: []string{"real-embed", "tts-1"}}},
		ModelAliases:   map[string]string{"embed-alias": "real-embed", "speech-alias": "tts-1"},
		APIKeys:        []config.APIKeyConfig{{Key: "sk-pass", Name: "pass-user", Allowed: []string{"embed-alias", "speech-alias"}}},
	}
	router := setupFeatureRouter(t, cfg)

	metrics.Reset()
	t.Cleanup(metrics.Reset)
	w := doFeatureRequest(router, "POST", "/v1/embeddings", `{"model":"embed-alias","input":["hello"],"encoding_format":"float","extra_field":{"x":1}}`, "sk-pass")
	if w.Code != http.StatusOK {
		t.Fatalf("embeddings expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"embedding"`) {
		t.Errorf("unexpected embeddings body: %s", w.Body.String())
	}
	mu.Lock()
	if seenPath != "/v1/embeddings" {
		t.Errorf("upstream path = %q", seenPath)
	}
	if seenAuth != "Bearer up-key" {
		t.Errorf("upstream auth = %q", seenAuth)
	}
	if seenJSON["model"] != "real-embed" {
		t.Errorf("alias not resolved in JSON body: %v", seenJSON)
	}
	if seenJSON["encoding_format"] != "float" || seenJSON["extra_field"] == nil {
		t.Errorf("unknown fields were not preserved: %v", seenJSON)
	}
	mu.Unlock()
	if snap := metrics.GetSnapshot(); snap.TokensIn != 5 {
		t.Errorf("expected usage tokens recorded in metrics, got %+v", snap)
	}

	// Multipart transcription with model alias.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "embed-alias")
	fw, _ := mw.CreateFormFile("file", "audio.wav")
	_, _ = fw.Write([]byte("WAVDATA"))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer sk-pass")
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req)
	if w2.Code != http.StatusOK {
		t.Fatalf("transcription expected 200, got %d: %s", w2.Code, w2.Body.String())
	}
	mu.Lock()
	if seenMultipartModel != "real-embed" {
		t.Errorf("multipart model alias not rewritten: %q", seenMultipartModel)
	}
	if seenMultipartFile != "WAVDATA" {
		t.Errorf("multipart file content changed: %q", seenMultipartFile)
	}
	mu.Unlock()

	// Binary audio response passthrough.
	w3 := doFeatureRequest(router, "POST", "/v1/audio/speech", `{"model":"speech-alias","input":"hello"}`, "sk-pass")
	if w3.Code != http.StatusOK || w3.Body.String() != "MP3DATA" {
		t.Fatalf("speech passthrough failed: %d %q", w3.Code, w3.Body.String())
	}
	if ct := w3.Header().Get("Content-Type"); ct != "audio/mpeg" {
		t.Errorf("expected audio/mpeg content type, got %q", ct)
	}
}

func TestFeature_ProtocolFieldsClaudeAndGemini(t *testing.T) {
	claude := &ClaudeToOpenAIAdaptor{}
	converted, err := claude.ConvertRequest(nil, &RelayInfo{ThinkingLevel: ""}, []byte(`{
		"model":"claude-x",
		"stream":true,
		"max_tokens":100,
		"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],
		"metadata":{"user_id":"user-123"},
		"output_config":{"effort":"high","format":{"type":"json_schema","name":"out","schema":{"type":"object"}}},
		"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}],
		"tools":[{"name":"f","description":"d","input_schema":{"type":"object"},"strict":true}]
	}`))
	if err != nil {
		t.Fatalf("claude convert failed: %v", err)
	}
	chatReq := converted.(*dto.OpenAIChatRequest)
	if chatReq.User != "user-123" {
		t.Errorf("metadata.user_id not mapped to user: %q", chatReq.User)
	}
	if chatReq.StreamOptions == nil || !chatReq.StreamOptions.IncludeUsage {
		t.Errorf("stream_options.include_usage not set")
	}
	if chatReq.ReasoningEffort != "high" {
		t.Errorf("output_config.effort not mapped: %q", chatReq.ReasoningEffort)
	}
	rf, _ := chatReq.ResponseFormat.(map[string]any)
	if rf["type"] != "json_schema" {
		t.Errorf("output_config.format not mapped: %v", chatReq.ResponseFormat)
	}
	if len(chatReq.Messages) < 2 || chatReq.Messages[0].CacheControl == nil {
		t.Errorf("system cache_control not preserved: %+v", chatReq.Messages)
	}
	if len(chatReq.Tools) != 1 || chatReq.Tools[0].Function == nil || chatReq.Tools[0].Function.Strict == nil || !*chatReq.Tools[0].Function.Strict {
		t.Errorf("tool strict not preserved: %+v", chatReq.Tools)
	}

	// Gemini: OpenAI -> Gemini structured output, penalties, seed, logprobs, thinking.
	seed := int64(42)
	topLogprobs := 3
	genReq := &dto.OpenAIChatRequest{
		Model:            "gemini",
		Messages:         []dto.OpenAIMessage{{Role: "user", Content: "hi"}},
		Seed:             &seed,
		FrequencyPenalty: floatPtr(0.5),
		PresencePenalty:  floatPtr(0.2),
		Logprobs:         boolPtr(true),
		TopLogprobs:      &topLogprobs,
		ReasoningEffort:  "high",
		ResponseFormat: map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": "out", "schema": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}}},
		},
	}
	gem, err := CovertOpenAI2Gemini(genReq)
	if err != nil {
		t.Fatalf("openai->gemini failed: %v", err)
	}
	genCfg := gem["generationConfig"].(map[string]any)
	if genCfg["responseMimeType"] != "application/json" || genCfg["responseSchema"] == nil {
		t.Errorf("response_format not mapped to Gemini: %v", genCfg)
	}
	if genCfg["seed"] != seed || genCfg["frequencyPenalty"] != 0.5 || genCfg["responseLogprobs"] != true || genCfg["logprobs"] != 3 {
		t.Errorf("generationConfig fields missing: %v", genCfg)
	}
	if gem["thinkingConfig"] == nil {
		t.Errorf("reasoning_effort not mapped to thinkingConfig")
	}

	// Gemini -> OpenAI reverse mapping.
	gemAdaptor := &GeminiToOpenAIAdaptor{}
	convertedGem, err := gemAdaptor.ConvertRequest(nil, &RelayInfo{OriginModel: "gemini"}, []byte(`{
		"contents":[{"role":"user","parts":[{"text":"hi"}]}],
		"generationConfig":{"responseMimeType":"application/json","responseSchema":{"type":"object"},"seed":7,"frequencyPenalty":0.4,"presencePenalty":0.3,"responseLogprobs":true,"logprobs":2,"topK":5},
		"thinkingConfig":{"thinkingBudget":2048,"includeThoughts":true},
		"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["f"]}}
	}`))
	if err != nil {
		t.Fatalf("gemini convert failed: %v", err)
	}
	toChat := convertedGem.(*dto.OpenAIChatRequest)
	if toChat.ResponseFormat == nil || toChat.Seed == nil || *toChat.Seed != 7 {
		t.Errorf("gemini response_format/seed not mapped: %+v", toChat)
	}
	if toChat.TopLogprobs == nil || *toChat.TopLogprobs != 2 || toChat.Logprobs == nil || !*toChat.Logprobs {
		t.Errorf("gemini logprobs not mapped: %+v", toChat)
	}
	if toChat.ReasoningEffort != "medium" {
		t.Errorf("gemini thinking budget mapping = %q", toChat.ReasoningEffort)
	}
	if toChat.ToolChoice == nil {
		t.Errorf("toolConfig not mapped to tool_choice")
	}
}

func TestFeature_ProtocolFieldsResponses(t *testing.T) {
	req := &dto.OpenAIResponsesRequest{
		Model:             "m",
		Input:             json.RawMessage(`"hi"`),
		Stream:            boolPtr(true),
		ParallelToolCalls: json.RawMessage(`false`),
		User:              json.RawMessage(`"u-1"`),
		Text:              json.RawMessage(`{"format":{"type":"json_schema","name":"out","schema":{"type":"object"},"strict":true}}`),
	}
	chatReq, err := ResponsesRequestToChatRequest(req, "")
	if err != nil {
		t.Fatalf("responses->chat failed: %v", err)
	}
	if chatReq.ResponseFormat == nil {
		t.Fatal("text.format not mapped to response_format")
	}
	rf := chatReq.ResponseFormat.(map[string]any)
	js := rf["json_schema"].(map[string]any)
	if rf["type"] != "json_schema" || js["name"] != "out" {
		t.Errorf("unexpected response_format: %v", rf)
	}
	if chatReq.ParallelToolCalls == nil || *chatReq.ParallelToolCalls {
		t.Errorf("parallel_tool_calls not preserved: %v", chatReq.ParallelToolCalls)
	}
	if chatReq.User != "u-1" {
		t.Errorf("user not preserved: %q", chatReq.User)
	}
	if chatReq.StreamOptions == nil || !chatReq.StreamOptions.IncludeUsage {
		t.Errorf("streaming should request usage in final chunk")
	}

	back, err := ChatRequestToResponsesRequest(chatReq)
	if err != nil {
		t.Fatalf("chat->responses failed: %v", err)
	}
	if !strings.Contains(string(back.Text), `"json_schema"`) || !strings.Contains(string(back.Text), `"out"`) {
		t.Errorf("response_format not mapped back to text.format: %s", back.Text)
	}
	if string(back.ParallelToolCalls) != "false" || string(back.User) != `"u-1"` {
		t.Errorf("parallel/user not preserved back: %s %s", back.ParallelToolCalls, back.User)
	}
}

func TestFeature_ResponsesStreamEvents(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"m","choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}`,
		``,
		`data: {"id":"chatcmpl-1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"f","arguments":"{\"a\":"}}]}}]}`,
		``,
		`data: {"id":"chatcmpl-1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"length"}],"usage":{"prompt_tokens":2,"completion_tokens":3}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(stream))}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	info := &RelayInfo{OriginModel: "m", StartTime: time.Now()}
	if err := (&ResponsesAdaptor{}).streamChatToResponses(c, resp, info); err != nil {
		t.Fatalf("stream conversion failed: %v", err)
	}
	out := w.Body.String()
	for _, want := range []string{
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.incomplete",
		`"reason":"max_output_tokens"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stream output missing %q:\n%s", want, out)
		}
	}
	if info.InputTokens != 2 || info.OutputTokens != 3 {
		t.Errorf("usage not captured: in=%d out=%d", info.InputTokens, info.OutputTokens)
	}

	// Upstream error chunk should produce error + response.failed.
	errResp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {\"error\":{\"message\":\"boom\"}}\n\n"))}
	w2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(w2)
	c2.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	if err := (&ResponsesAdaptor{}).streamChatToResponses(c2, errResp, &RelayInfo{OriginModel: "m", StartTime: time.Now()}); err != nil {
		t.Fatalf("error stream failed: %v", err)
	}
	out2 := w2.Body.String()
	if !strings.Contains(out2, "event") && !strings.Contains(out2, `"type":"error"`) {
		t.Errorf("expected error event, got %s", out2)
	}
	if !strings.Contains(out2, `"type":"response.failed"`) {
		t.Errorf("expected response.failed event, got %s", out2)
	}
}

func TestFeature_ConfigValidationNewFields(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			DefaultChannel: "a",
			Channels:       []config.ChannelConfig{{Name: "a", Format: "openai"}},
			Routing:        config.RoutingConfig{Strategy: "weighted"},
			Retry:          config.RetryConfig{InitialBackoff: "10ms", MaxBackoff: "1s", Multiplier: 2, Jitter: 0.1},
		}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("valid new config rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"bad strategy", func(c *config.Config) { c.Routing.Strategy = "bogus" }},
		{"negative weight", func(c *config.Config) { c.Channels[0].Weight = -1 }},
		{"negative concurrency", func(c *config.Config) { c.Channels[0].MaxConcurrent = -1 }},
		{"negative quota", func(c *config.Config) { c.APIKeys = []config.APIKeyConfig{{Key: "k", RPM: -1}} }},
		{"bad backoff", func(c *config.Config) { c.Retry.InitialBackoff = "soon" }},
		{"bad jitter", func(c *config.Config) { c.Retry.Jitter = 1.5 }},
		{"bad shutdown timeout", func(c *config.Config) { c.Server.ShutdownTimeout = "-1s" }},
		{"bad watch interval", func(c *config.Config) { c.Server.WatchInterval = "0" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(cfg)
			if err := cfg.Validate(); err == nil {
				t.Errorf("expected validation error for %s", tc.name)
			}
		})
	}
}

func floatPtr(v float64) *float64 { return &v }
