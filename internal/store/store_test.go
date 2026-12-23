package store

import (
	"strings"
	"testing"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/secretbox"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	box, err := secretbox.FromKey(make([]byte, secretbox.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func sampleSettings() mail.Settings {
	return mail.Settings{
		Email: "user@qq.com", ProviderKind: "qq",
		IMAPHost: "imap.qq.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.qq.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthAppPassword,
	}
}

func TestAccountCRUDAndSecretMasking(t *testing.T) {
	s := newTestStore(t)
	const secret = "auth-code-1234567890"
	account, err := s.CreateAccount(sampleSettings(), secret)
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if account.SecretMask == "" || strings.Contains(account.SecretMask, secret) {
		t.Fatalf("mask = %q, must not contain the secret", account.SecretMask)
	}
	// Ciphertext at rest, plaintext only through Secret().
	var raw string
	if err := s.db.QueryRow(`SELECT secret_encrypted FROM accounts WHERE id=?`, account.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, secret) {
		t.Fatal("secret stored in plaintext")
	}
	if got, err := s.Secret(account.ID); err != nil || got != secret {
		t.Fatalf("Secret = %q, %v", got, err)
	}
	if _, err := s.CreateAccount(sampleSettings(), secret); err == nil {
		t.Fatal("duplicate email should fail")
	}

	// Update without a secret keeps the stored one.
	settings := sampleSettings()
	settings.DisplayName = "主邮箱"
	updated, err := s.UpdateAccount(account.ID, settings, "", true)
	if err != nil {
		t.Fatalf("UpdateAccount: %v", err)
	}
	if updated.Settings.DisplayName != "主邮箱" {
		t.Fatalf("display name = %q", updated.Settings.DisplayName)
	}
	if got, _ := s.Secret(account.ID); got != secret {
		t.Fatalf("secret changed on empty update: %q", got)
	}

	accounts, err := s.ListAccounts()
	if err != nil || len(accounts) != 1 {
		t.Fatalf("ListAccounts = %v, %v", accounts, err)
	}
	if err := s.DeleteAccount(account.ID); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	if _, err := s.GetAccount(account.ID); err != ErrNotFound {
		t.Fatalf("GetAccount after delete = %v, want ErrNotFound", err)
	}
}

func TestSchemaVersionAndMigrationIdempotent(t *testing.T) {
	s := newTestStore(t)
	v, err := s.SchemaVersion()
	if err != nil {
		t.Fatal(err)
	}
	if v != len(migrations) {
		t.Fatalf("schema version = %d, want %d", v, len(migrations))
	}
	if err := s.Migrate(); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	if v2, _ := s.SchemaVersion(); v2 != v {
		t.Fatalf("version changed on re-migrate: %d -> %d", v, v2)
	}
	// A database from a newer build is refused.
	if _, err := s.db.Exec(`PRAGMA user_version = 999`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err == nil {
		t.Fatal("Migrate should refuse a newer schema")
	}
}

func TestMaskRevealsAtMostFourChars(t *testing.T) {
	const code = "abcd1234efgh5678" // 16-char authorization code
	mask := secretbox.Mask(code)
	if mask != "ab…78" {
		t.Fatalf("Mask(16-char) = %q, want ab…78", mask)
	}
	if secretbox.Mask("short") != "…" || secretbox.Mask("") != "" {
		t.Fatalf("short mask = %q", secretbox.Mask("short"))
	}
	if !secretbox.IsMask(mask) {
		t.Fatal("IsMask should recognise the mask")
	}
}
