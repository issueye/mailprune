package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLogRotationAndRedaction: the file rolls at the size cap
// keeping bounded backups, and subject/credential fields never
// reach disk.
func TestLogRotationAndRedaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailprune.log")
	logger := New(path, LevelInfo)
	logger.MaxBytes = 300
	logger.Keep = 2
	for i := 0; i < 30; i++ {
		logger.Info("Sync ok", map[string]any{
			"email": "user@example.com", "folders": i,
			"subject": "secret subject line", "password": "hunter2",
			"body": "mail body text",
		})
	}
	logger.Close()
	for _, suffix := range []string{"", ".1", ".2"} {
		raw, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatalf("missing rotated log %q: %v", suffix, err)
		}
		for _, leaked := range []string{"secret subject line", "hunter2", "mail body text"} {
			if strings.Contains(string(raw), leaked) {
				t.Fatalf("log %q leaked %q:\n%s", suffix, leaked, raw)
			}
		}
		if !strings.Contains(string(raw), "[redacted]") {
			t.Fatalf("log %q has no redaction marker:\n%s", suffix, raw)
		}
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("log.3 exists past Keep=2 (err %v)", err)
	}
}
