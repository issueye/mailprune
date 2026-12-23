// Package logging writes the line log: stable, greppable, never with secrets.
//
//	[2026-12-23T10:21:36.123Z] [info] Account added {"email":"a@example.com"}
package logging

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Level is a log severity.
type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
	levelOff
)

// ParseLevel maps "debug"/"info"/"warn"/"error" to a Level.
func ParseLevel(s string) Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return LevelDebug
	case "warn", "warning":
		return LevelWarn
	case "error":
		return LevelError
	default:
		return LevelInfo
	}
}

func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "debug"
	case LevelWarn:
		return "warn"
	case LevelError:
		return "error"
	default:
		return "info"
	}
}

// Rotation bounds: the log file rolls at MaxBytes, keeping Keep
// numbered backups (mailprune.log.1 … .3); older ones are deleted.
// A mail client running for years must not grow one unbounded log.
const (
	DefaultMaxBytes = 5 << 20
	DefaultKeep     = 3
)

// Logger writes lines to stdout and, when configured, to a file.
type Logger struct {
	mu    sync.Mutex
	level Level
	file  *os.File
	path  string
	size  int64
	// MaxBytes/Keep bound rotation; zero means the defaults.
	// Tests shrink them.
	MaxBytes int64
	Keep     int
}

// New opens a logger appending to path (created with parent dirs); an empty
// path logs to stdout only. A file that cannot be opened degrades to stdout.
func New(path string, level Level) *Logger {
	l := &Logger{level: level, path: path,
		MaxBytes: DefaultMaxBytes, Keep: DefaultKeep}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
			if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				l.file = f
				if info, err := f.Stat(); err == nil {
					l.size = info.Size()
				}
			}
		}
	}
	return l
}

// Discard returns a logger that drops everything (tests).
func Discard() *Logger { return &Logger{level: levelOff} }

// Path returns the log file path, possibly empty.
func (l *Logger) Path() string { return l.path }

func (l *Logger) Debug(msg string, fields map[string]any) { l.log(LevelDebug, msg, fields) }
func (l *Logger) Info(msg string, fields map[string]any)  { l.log(LevelInfo, msg, fields) }
func (l *Logger) Warn(msg string, fields map[string]any)  { l.log(LevelWarn, msg, fields) }
func (l *Logger) Error(msg string, fields map[string]any) { l.log(LevelError, msg, fields) }

// Close releases the log file.
func (l *Logger) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

// redactedKeys are field names that must never reach the log:
// mail content (subject/body) and credentials. Callers should not
// pass them at all; this is the defense-in-depth net so a future
// call site cannot leak them by accident.
func isRedactedKey(key string) bool {
	k := strings.ToLower(key)
	for _, marker := range []string{
		"subject", "body", "secret", "password", "passwd",
		"token", "authorization", "credential", "auth_code",
	} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	return false
}

func (l *Logger) log(level Level, msg string, fields map[string]any) {
	if l == nil || level < l.level {
		return
	}
	line := fmt.Sprintf("[%s] [%s] %s", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), level, msg)
	if len(fields) > 0 {
		safe := make(map[string]any, len(fields))
		for k, v := range fields {
			if isRedactedKey(k) {
				safe[k] = "[redacted]"
			} else {
				safe[k] = v
			}
		}
		if raw, err := json.Marshal(safe); err == nil {
			line += " " + string(raw)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintln(os.Stdout, line)
	if l.file != nil {
		l.rotateLocked(int64(len(line) + 1))
		if l.file != nil {
			n, _ := fmt.Fprintln(l.file, line)
			l.size += int64(n)
		}
	}
}

// rotateLocked rolls the log file when the next line would pass
// MaxBytes: path -> path.1 -> path.2 …, deleting past Keep, then
// reopens a fresh file. Rotation failure degrades to appending.
func (l *Logger) rotateLocked(next int64) {
	maxBytes := l.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if l.size == 0 || l.size+next <= maxBytes {
		return
	}
	keep := l.Keep
	if keep <= 0 {
		keep = DefaultKeep
	}
	_ = l.file.Close()
	l.file = nil
	_ = os.Remove(fmt.Sprintf("%s.%d", l.path, keep))
	for i := keep - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", l.path, i),
			fmt.Sprintf("%s.%d", l.path, i+1))
	}
	_ = os.Rename(l.path, l.path+".1")
	if f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		l.file = f
		l.size = 0
	}
}
