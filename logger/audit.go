package logger

import (
	"encoding/json"
	"os"
	"sync"
)

// AuditEntry represents a single audit log entry
type AuditEntry struct {
	RequestID     string `json:"request_id"`
	Timestamp     string `json:"timestamp"`
	APIKeyName    string `json:"api_key"`
	ChannelName   string `json:"channel"`
	Model         string `json:"model"`
	InTokens      int    `json:"in_tokens"`
	OutTokens     int    `json:"out_tokens"`
	Duration      int64  `json:"duration_ms"`
	FirstTokenMS  int64  `json:"first_token_ms,omitempty"`
	IsStream      bool   `json:"is_stream"`
	StatusCode    int    `json:"status_code"`
	Error         string `json:"error,omitempty"`
}

var auditMu sync.Mutex

// WriteAudit appends an audit entry to the JSONL file
func WriteAudit(entry AuditEntry, auditFile string) error {
	if auditFile == "" {
		return nil
	}

	auditMu.Lock()
	defer auditMu.Unlock()

	file, err := os.OpenFile(auditFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	defer file.Close()

	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}

	b = append(b, '\n')
	_, err = file.Write(b)
	return err
}