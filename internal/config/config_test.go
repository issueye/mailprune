package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestQuietHoursDefaultOn: quiet hours default on (22→8), an absent
// field keeps the default, an explicit false is honored and
// persists.
func TestQuietHoursDefaultOn(t *testing.T) {
	if !Defaults().QuietHoursEnabled() {
		t.Fatal("defaults quiet hours off, want on")
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"logLevel":"info"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if !store.Get().QuietHoursEnabled() || store.Get().QuietStart != 22 ||
		store.Get().QuietEnd != 8 {
		t.Fatalf("absent field = %+v, want quiet on 22→8", store.Get())
	}
	off := false
	if err := store.Update(func(snap *Snapshot) { snap.QuietHours = &off }); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Get().QuietHoursEnabled() {
		t.Fatal("explicit quietHours=false not honored")
	}
}
