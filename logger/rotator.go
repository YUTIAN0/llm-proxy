package logger

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"strings"
)

// Rotator implements io.Writer with file rotation
type Rotator struct {
	mu       sync.Mutex
	file     *os.File
	path     string
	maxSize  int64
	maxFiles int
	current  int64
}

// NewRotator creates a new file rotator
// maxFiles: number of old files to keep (0 = no rotation)
func NewRotator(path string, maxSize int64, maxFiles int) (*Rotator, error) {
	if maxSize <= 0 {
		maxSize = 100 * 1024 * 1024 // default 100MB
	}
	if maxFiles <= 0 {
		maxFiles = 3
	}

	// Ensure parent directory exists
	dir := filepath.Dir(path)
	if dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, err
		}
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, err
	}

	// Get current file size
	info, _ := file.Stat()
	currentSize := int64(0)
	if info != nil {
		currentSize = info.Size()
	}

	return &Rotator{
		file:     file,
		path:     path,
		maxSize:  maxSize,
		maxFiles: maxFiles,
		current:  currentSize,
	}, nil
}

// Write implements io.Writer
func (r *Rotator) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Check if rotation needed
	if r.current+int64(len(p)) > r.maxSize {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}

	n, err := r.file.Write(p)
	r.current += int64(n)
	return n, err
}

// rotate performs the file rotation
func (r *Rotator) rotate() error {
	r.file.Close()

	// Delete oldest file
	oldest := fmt.Sprintf("%s.%d", r.path, r.maxFiles)
	os.Remove(oldest)

	// Shift existing files
	for i := r.maxFiles - 1; i >= 1; i-- {
		src := r.path
		if i > 1 {
			src = fmt.Sprintf("%s.%d", r.path, i-1)
		}
		dst := fmt.Sprintf("%s.%d", r.path, i)
		_ = os.Rename(src, dst)
	}

	// Create new file
	file, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}

	r.file = file
	r.current = 0
	return nil
}

// Close closes the rotator
func (r *Rotator) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file != nil {
		r.file.Close()
	}
}

// FormatSize formats a size string like "100MB" into bytes
func FormatSize(s string) int64 {
	var val int64
	var unit string
	_, err := fmt.Sscanf(s, "%d%s", &val, &unit)
	if err != nil {
		return 100 * 1024 * 1024
	}
	switch strings.ToUpper(unit) {
	case "KB":
		return val * 1024
	case "MB":
		return val * 1024 * 1024
	case "GB":
		return val * 1024 * 1024 * 1024
	default:
		return val
	}
}