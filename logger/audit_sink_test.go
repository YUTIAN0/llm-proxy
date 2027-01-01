package logger

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type recordingAuditSink struct {
	entries []AuditEntry
	err     error
}

func (s *recordingAuditSink) WriteAudit(entry AuditEntry) error {
	s.entries = append(s.entries, entry)
	return s.err
}

func TestWriteAuditSinkWithoutFile(t *testing.T) {
	sink := &recordingAuditSink{}
	SetAuditSink(sink)
	t.Cleanup(func() { SetAuditSink(nil) })
	if !HasAuditSink() {
		t.Fatal("HasAuditSink should be true")
	}
	if err := WriteAudit(AuditEntry{RequestID: "r1", Model: "m"}, ""); err != nil {
		t.Fatalf("WriteAudit failed: %v", err)
	}
	if len(sink.entries) != 1 || sink.entries[0].RequestID != "r1" {
		t.Fatalf("sink did not receive entry: %+v", sink.entries)
	}
	SetAuditSink(nil)
	if HasAuditSink() {
		t.Fatal("HasAuditSink should be false after clearing")
	}
	if err := WriteAudit(AuditEntry{RequestID: "r2"}, ""); err != nil {
		t.Fatalf("WriteAudit without sink/file should be a no-op: %v", err)
	}
}

func TestWriteAuditSinkAndFile(t *testing.T) {
	sink := &recordingAuditSink{}
	SetAuditSink(sink)
	t.Cleanup(func() { SetAuditSink(nil) })
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	entry := AuditEntry{RequestID: "r-file", Model: "m", StatusCode: 200}
	if err := WriteAudit(entry, path); err != nil {
		t.Fatalf("WriteAudit failed: %v", err)
	}
	if len(sink.entries) != 1 || sink.entries[0].RequestID != "r-file" {
		t.Fatalf("sink did not receive entry: %+v", sink.entries)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit file: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("audit file is empty")
	}

	// A sink error is returned when the file write succeeds.
	sink.err = errors.New("sink failed")
	if err := WriteAudit(entry, ""); !errors.Is(err, sink.err) {
		t.Fatalf("sink error not returned: %v", err)
	}

	// A JSONL file failure must not prevent delivery to the persistent sink.
	sink.err = nil
	badPath := t.TempDir()
	badEntry := AuditEntry{RequestID: "r-bad-file"}
	if err := WriteAudit(badEntry, badPath); err == nil {
		t.Fatal("expected error for unwritable audit file path")
	}
	if len(sink.entries) == 0 || sink.entries[len(sink.entries)-1].RequestID != "r-bad-file" {
		t.Fatalf("sink should still receive entry when audit file fails: %+v", sink.entries)
	}
}
