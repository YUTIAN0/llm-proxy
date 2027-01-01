package logger

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

// Level represents log level
type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO"
	case LevelWarn:
		return "WARN"
	case LevelError:
		return "ERROR"
	default:
		return "UNKNOWN"
	}
}

func parseLevel(s string) Level {
	switch strings.ToLower(s) {
	case "debug":
		return LevelDebug
	case "info":
		return LevelInfo
	case "warn":
		return LevelWarn
	case "error":
		return LevelError
	default:
		return LevelInfo
	}
}

// Fields is a convenience type for structured log fields
type Fields map[string]any

// Config holds logger configuration
type Config struct {
	Level     string `yaml:"level"`
	File      string `yaml:"file"`
	MaxSize   string `yaml:"max_size"`
	MaxFiles  int    `yaml:"max_files"`
	AuditFile string `yaml:"audit_file"`
	Format    string `yaml:"format"`
}

// Logger is the core logger
type Logger struct {
	level  Level
	writer io.Writer
	format string // "text" or "json"
	mu     sync.Mutex
}

// global logger instance
var (
	global   *Logger
	globalMu sync.RWMutex
)

// ParseSize parses a size string like "100MB" to bytes
func ParseSize(s string) (int64, error) {
	if s == "" {
		return 100 * 1024 * 1024, nil // default 100MB
	}
	var val int64
	var unit string
	n, err := fmt.Sscanf(s, "%d%s", &val, &unit)
	if err != nil && n == 1 {
		// Just number, no unit
		return val, nil
	}
	if err != nil {
		return 0, err
	}
	switch strings.ToUpper(unit) {
	case "KB":
		return val * 1024, nil
	case "MB":
		return val * 1024 * 1024, nil
	case "GB":
		return val * 1024 * 1024 * 1024, nil
	default:
		return val, nil
	}
}

func getGlobal() *Logger {
	globalMu.RLock()
	l := global
	globalMu.RUnlock()
	if l != nil {
		return l
	}
	globalMu.Lock()
	defer globalMu.Unlock()
	if global == nil {
		global = &Logger{
			level:  LevelInfo,
			writer: os.Stdout,
			format: "text",
		}
	}
	return global
}

// Init initializes the global logger
func Init(cfg Config) error {
	levelName := cfg.Level
	if debugEnvEnabled() {
		levelName = "debug"
	}
	format := cfg.Format
	if format == "" {
		format = "text"
	}

	var writers []io.Writer
	writers = append(writers, os.Stdout)

	if cfg.File != "" {
		maxSize, err := ParseSize(cfg.MaxSize)
		if err != nil {
			return err
		}
		rotator, err := NewRotator(cfg.File, maxSize, cfg.MaxFiles)
		if err != nil {
			return err
		}
		writers = append(writers, rotator)
	}

	newLogger := &Logger{
		level:  parseLevel(levelName),
		writer: io.MultiWriter(writers...),
		format: format,
	}
	globalMu.Lock()
	global = newLogger
	globalMu.Unlock()

	// Set Go's standard logger to use the same writer so existing log calls still work
	log.SetOutput(newLogger.writer)
	log.SetFlags(0)

	return nil
}

// debugEnvEnabled reports whether debug logging is enabled via LLM_PROXY_DEBUG.
func debugEnvEnabled() bool {
	v := strings.TrimSpace(os.Getenv("LLM_PROXY_DEBUG"))
	if v == "" {
		return false
	}
	switch strings.ToLower(v) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// log is the core logging function
func (l *Logger) log(level Level, msg string, fields Fields) {
	if level < l.level {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	ts := time.Now().Format("2006/01/02 15:04:05.000")

	if l.format == "json" {
		entry := map[string]any{
			"level":   level.String(),
			"time":    ts,
			"message": msg,
		}
		for k, v := range fields {
			entry[k] = v
		}
		b, _ := json.Marshal(entry)
		fmt.Fprintln(l.writer, string(b))
		return
	}

	// Text format
	var b bytes.Buffer
	b.Grow(64 + len(msg))
	b.WriteByte('[')
	b.WriteString(level.String())
	b.WriteString("] ")
	b.WriteString(msg)
	for k, v := range fields {
		b.WriteString(" | ")
		b.WriteString(k)
		b.WriteByte('=')
		fmt.Fprintf(&b, "%v", v)
	}
	b.WriteByte('\n')
	_, _ = l.writer.Write(b.Bytes())
}

// Info logs at INFO level
func Info(msg string, fields ...Fields) {
	getGlobal().log(LevelInfo, msg, mergeFields(fields))
}

// Warn logs at WARN level
func Warn(msg string, fields ...Fields) {
	getGlobal().log(LevelWarn, msg, mergeFields(fields))
}

// Error logs at ERROR level
func Error(msg string, fields ...Fields) {
	getGlobal().log(LevelError, msg, mergeFields(fields))
}

// Debug logs at DEBUG level
func Debug(msg string, fields ...Fields) {
	getGlobal().log(LevelDebug, msg, mergeFields(fields))
}

// IsDebug returns true if debug logging is enabled
func IsDebug() bool {
	return getGlobal().level <= LevelDebug
}

// InfoEnabled reports whether INFO-level logs will be emitted.
func InfoEnabled() bool {
	return getGlobal().level <= LevelInfo
}

// mergeFields merges multiple Fields into one
func mergeFields(fields []Fields) Fields {
	if len(fields) == 0 {
		return nil
	}
	if len(fields) == 1 {
		return fields[0]
	}
	merged := make(Fields)
	for _, f := range fields {
		for k, v := range f {
			merged[k] = v
		}
	}
	return merged
}

// Request returns a RequestLogger that always includes the request ID
func Request(reqID string) *RequestLogger {
	return &RequestLogger{parent: getGlobal(), reqID: reqID}
}

// RequestLogger is a logger that always includes request ID
type RequestLogger struct {
	parent *Logger
	reqID  string
}

func (rl *RequestLogger) log(level Level, msg string, fields Fields) {
	if level < rl.parent.level {
		return
	}

	// Copy before adding request_id so a caller-owned map is not mutated
	// (and remains safe if reused concurrently).
	cloned := make(Fields, len(fields)+1)
	for k, v := range fields {
		cloned[k] = v
	}
	cloned["request_id"] = rl.reqID

	rl.parent.log(level, msg, cloned)
}

// Info logs at INFO level
func (rl *RequestLogger) Info(msg string, fields ...Fields) {
	rl.log(LevelInfo, msg, mergeFields(fields))
}

// Warn logs at WARN level
func (rl *RequestLogger) Warn(msg string, fields ...Fields) {
	rl.log(LevelWarn, msg, mergeFields(fields))
}

// Error logs at ERROR level
func (rl *RequestLogger) Error(msg string, fields ...Fields) {
	rl.log(LevelError, msg, mergeFields(fields))
}

// Debug logs at DEBUG level
func (rl *RequestLogger) Debug(msg string, fields ...Fields) {
	rl.log(LevelDebug, msg, mergeFields(fields))
}
