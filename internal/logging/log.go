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

// Logger writes lines to stdout and, when configured, to a file.
type Logger struct {
	mu    sync.Mutex
	level Level
	file  *os.File
	path  string
}

// New opens a logger appending to path (created with parent dirs); an empty
// path logs to stdout only. A file that cannot be opened degrades to stdout.
func New(path string, level Level) *Logger {
	l := &Logger{level: level, path: path}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
			if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				l.file = f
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

func (l *Logger) log(level Level, msg string, fields map[string]any) {
	if l == nil || level < l.level {
		return
	}
	line := fmt.Sprintf("[%s] [%s] %s", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), level, msg)
	if len(fields) > 0 {
		if raw, err := json.Marshal(fields); err == nil {
			line += " " + string(raw)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintln(os.Stdout, line)
	if l.file != nil {
		fmt.Fprintln(l.file, line)
	}
}
