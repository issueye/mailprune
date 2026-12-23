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
	// Notifications enables new-mail system notifications (P5).
	// Pointer so an absent field means the default (on), while an
	// explicit false in the file is honored.
	Notifications *bool `json:"notifications,omitempty"`
	// QuietHours silences notification popups (badge still updates)
	// between QuietStart and QuietEnd local hours, e.g. 22 → 8.
	// Pointer so an absent field means the default (on — quiet
	// hours are opt-out), while an explicit false is honored.
	QuietHours *bool `json:"quietHours,omitempty"`
	QuietStart int   `json:"quietStart,omitempty"`
	QuietEnd   int   `json:"quietEnd,omitempty"`
	// ListWidth is the message-list pane width in DIPs (draggable
	// divider, P10); 0 means the default.
	ListWidth int `json:"listWidth,omitempty"`
	// CloseToTray keeps the app running in the system tray when the
	// window closes (P11). Pointer: absent means on.
	CloseToTray *bool `json:"closeToTray,omitempty"`
	// RailCollapsed shrinks the left rail to icons only (P15).
	RailCollapsed bool `json:"railCollapsed,omitempty"`
}

// CloseToTrayEnabled reports the effective close-to-tray switch
// (default on; quitting is explicit from the tray menu).
func (s Snapshot) CloseToTrayEnabled() bool {
	return s.CloseToTray == nil || *s.CloseToTray
}

// Defaults returns the built-in configuration.
func Defaults() Snapshot {
	on := true
	quiet := true
	return Snapshot{LogLevel: "info", Notifications: &on,
		QuietHours: &quiet, QuietStart: 22, QuietEnd: 8}
}

// QuietHoursEnabled reports the effective quiet-hours switch
// (default on, 22 → 8).
func (s Snapshot) QuietHoursEnabled() bool {
	return s.QuietHours == nil || *s.QuietHours
}

// NotificationsEnabled reports the effective notification switch.
func (s Snapshot) NotificationsEnabled() bool {
	return s.Notifications == nil || *s.Notifications
}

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
		if file.Notifications != nil {
			s.snap.Notifications = file.Notifications
		}
		if file.QuietHours != nil {
			s.snap.QuietHours = file.QuietHours
		}
		if file.QuietStart != 0 || file.QuietEnd != 0 {
			s.snap.QuietStart, s.snap.QuietEnd = file.QuietStart, file.QuietEnd
		}
		if file.ListWidth != 0 {
			s.snap.ListWidth = file.ListWidth
		}
		if file.CloseToTray != nil {
			s.snap.CloseToTray = file.CloseToTray
		}
		s.snap.RailCollapsed = file.RailCollapsed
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

// Update mutates the snapshot and persists it atomically.
func (s *Store) Update(fn func(*Snapshot)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.snap)
	return s.write()
}
