package secretbox

import (
	"os"
	"path/filepath"
	"testing"
)

// TestKeyFilePermissions: a fresh key is 0600, and a key left
// group/world-readable is tightened on load.
func TestKeyFilePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", ".secret.key")
	box, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key mode = %o, want 600", info.Mode().Perm())
	}
	encrypted, err := box.Encrypt("auth-code")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	box2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, _ = os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key mode after reopen = %o, want tightened 600", info.Mode().Perm())
	}
	plain, err := box2.Decrypt(encrypted)
	if err != nil || plain != "auth-code" {
		t.Fatalf("decrypt = %q, %v", plain, err)
	}
	// Wrong key fails loudly.
	other, _ := FromKey(make([]byte, KeySize))
	if _, err := other.Decrypt(encrypted); err == nil {
		t.Fatal("wrong key decrypted successfully")
	}
}
