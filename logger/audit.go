package logger

import (
	"encoding/json"
	"sync"
)

// AuditEntry represents a single audit log entry
type AuditEntry struct {
	RequestID                string         `json:"request_id"`
	Timestamp                string         `json:"timestamp"`
	Endpoint                 string         `json:"endpoint,omitempty"`
	Method                   string         `json:"method,omitempty"`
	Format                   string         `json:"format,omitempty"`
	UpstreamFormat           string         `json:"upstream_format,omitempty"`
	ClientIP                 string         `json:"client_ip,omitempty"`
	UserAgent                string         `json:"user_agent,omitempty"`
	APIKeyName               string         `json:"api_key"`
	ChannelName              string         `json:"channel"`
	Model                    string         `json:"model"`
	UpstreamModel            string         `json:"upstream_model,omitempty"`
	InTokens                 int            `json:"in_tokens"`
	OutTokens                int            `json:"out_tokens"`
	TotalTokens              int            `json:"total_tokens,omitempty"`
	CacheReadTokens          int            `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens      int            `json:"cache_creation_tokens,omitempty"`
	CacheCreation5MTokens    int            `json:"cache_creation_5m_tokens,omitempty"`
	CacheCreation1HTokens    int            `json:"cache_creation_1h_tokens,omitempty"`
	ReasoningTokens          int            `json:"reasoning_tokens,omitempty"`
	InputAudioTokens         int            `json:"input_audio_tokens,omitempty"`
	InputImageTokens         int            `json:"input_image_tokens,omitempty"`
	InputTextTokens          int            `json:"input_text_tokens,omitempty"`
	OutputAudioTokens        int            `json:"output_audio_tokens,omitempty"`
	OutputTextTokens         int            `json:"output_text_tokens,omitempty"`
	AcceptedPredictionTokens int            `json:"accepted_prediction_tokens,omitempty"`
	RejectedPredictionTokens int            `json:"rejected_prediction_tokens,omitempty"`
	ToolUsePromptTokens      int            `json:"tool_use_prompt_tokens,omitempty"`
	CacheTokensByModality    map[string]int `json:"cache_tokens_by_modality,omitempty"`
	ThoughtsTokensByModality map[string]int `json:"thoughts_tokens_by_modality,omitempty"`
	RetryCount               int            `json:"retry_count,omitempty"`
	AttemptedChannels        []string       `json:"attempted_channels,omitempty"`
	UpstreamDurationMS       int64          `json:"upstream_duration_ms,omitempty"`
	QueueDurationMS          int64          `json:"queue_duration_ms,omitempty"`
	UpstreamErrorType        string         `json:"upstream_error_type,omitempty"`
	UpstreamErrorCode        string         `json:"upstream_error_code,omitempty"`
	Duration                 int64          `json:"duration_ms"`
	FirstTokenMS             int64          `json:"first_token_ms,omitempty"`
	IsStream                 bool           `json:"is_stream"`
	StatusCode               int            `json:"status_code"`
	Error                    string         `json:"error,omitempty"`
	ResponseCache            string         `json:"response_cache,omitempty"`
}

var (
	auditMu      sync.Mutex
	auditWriters sync.Map // path -> *Rotator
	auditSinkMu  sync.RWMutex
	auditSink    AuditSink
)

// AuditSink receives completed audit entries for durable persistence.
type AuditSink interface {
	WriteAudit(entry AuditEntry) error
}

// SetAuditSink installs or clears the persistent audit sink.
func SetAuditSink(sink AuditSink) {
	auditSinkMu.Lock()
	auditSink = sink
	auditSinkMu.Unlock()
}

// HasAuditSink reports whether a persistent audit sink is installed.
func HasAuditSink() bool {
	auditSinkMu.RLock()
	sink := auditSink
	auditSinkMu.RUnlock()
	return sink != nil
}

func currentAuditSink() AuditSink {
	auditSinkMu.RLock()
	sink := auditSink
	auditSinkMu.RUnlock()
	return sink
}

// WriteAudit appends an audit entry to the JSONL file, reusing a pooled
// rotating writer per path instead of opening/closing the file per request.
// When a persistent audit sink is installed, the entry is also delivered there.
func WriteAudit(entry AuditEntry, auditFile string) error {
	sink := currentAuditSink()
	if auditFile == "" && sink == nil {
		return nil
	}

	var fileErr error
	if auditFile != "" {
		b, err := json.Marshal(entry)
		if err != nil {
			fileErr = err
		} else {
			fileErr = appendAuditFile(auditFile, append(b, '\n'))
		}
	}
	var sinkErr error
	if sink != nil {
		sinkErr = sink.WriteAudit(entry)
	}
	if fileErr != nil {
		return fileErr
	}
	return sinkErr
}

func appendAuditFile(auditFile string, b []byte) error {
	if v, ok := auditWriters.Load(auditFile); ok {
		_, err := v.(*Rotator).Write(b)
		return err
	}
	auditMu.Lock()
	var rotator *Rotator
	if v, ok := auditWriters.Load(auditFile); ok {
		rotator = v.(*Rotator)
	} else {
		r, err := NewRotator(auditFile, 100*1024*1024, 3)
		if err != nil {
			auditMu.Unlock()
			return err
		}
		actual, loaded := auditWriters.LoadOrStore(auditFile, r)
		if loaded {
			r.Close()
			rotator = actual.(*Rotator)
		} else {
			rotator = r
		}
	}
	auditMu.Unlock()
	_, err := rotator.Write(b)
	return err
}
