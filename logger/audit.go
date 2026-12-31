package logger

import (
	"encoding/json"
	"sync"
)

// AuditEntry represents a single audit log entry
type AuditEntry struct {
	RequestID    string `json:"request_id"`
	Timestamp    string `json:"timestamp"`
	APIKeyName   string `json:"api_key"`
	ChannelName  string `json:"channel"`
	Model        string `json:"model"`
	InTokens     int    `json:"in_tokens"`
	OutTokens    int    `json:"out_tokens"`
	Duration     int64  `json:"duration_ms"`
	FirstTokenMS int64  `json:"first_token_ms,omitempty"`
	IsStream     bool   `json:"is_stream"`
	StatusCode   int    `json:"status_code"`
	Error        string `json:"error,omitempty"`
}

var (
	auditMu      sync.Mutex
	auditWriters sync.Map // path -> *Rotator
)

// WriteAudit appends an audit entry to the JSONL file, reusing a pooled
// rotating writer per path instead of opening/closing the file per request.
func WriteAudit(entry AuditEntry, auditFile string) error {
	if auditFile == "" {
		return nil
	}

	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	b = append(b, '\n')

	auditMu.Lock()
	defer auditMu.Unlock()

	var rotator *Rotator
	if v, ok := auditWriters.Load(auditFile); ok {
		rotator = v.(*Rotator)
	} else {
		r, err := NewRotator(auditFile, 100*1024*1024, 3)
		if err != nil {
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

	_, err = rotator.Write(b)
	return err
}
