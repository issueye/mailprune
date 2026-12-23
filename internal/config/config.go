// Package config is the JSON configuration file: a small snapshot with
// environment overrides, written atomically.
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// Snapshot is the effective configuration.
type Snapshot struct {
	LogLevel string `json:"logLevel"`
}

// Defaults returns the built-in configuration.
func Defaults() Snapshot { return Snapshot{LogLevel: "info"} }

// Store owns the config file.
type Store struct {
	mu   sync.RWMutex
	path string
	snap Snapshot
}

// Open loads the config at path, creating it with defaults when absent.
// MAILPRUNE_LOG_LEVEL overrides the file value.
func Open(path string) (*Store, error) {
	s := &Store{path: path, snap: Defaults()}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		var file Snapshot
		if err := json.Unmarshal(raw, &file); err != nil {
			return nil, err
		}
		if file.LogLevel != "" {
			s.snap.LogLevel = file.LogLevel
		}
	case os.IsNotExist(err):
		if err := s.write(); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	if v := os.Getenv("MAILPRUNE_LOG_LEVEL"); v != "" {
		s.snap.LogLevel = v
	}
	return s, nil
}

// Get returns the effective snapshot.
func (s *Store) Get() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snap
}

// Path returns the config file path.
func (s *Store) Path() string { return s.path }

func (s *Store) write() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s.snap, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
