package store

import (
	"strings"
	"testing"

	"github.com/learningdog1/mailprune/internal/mail"
)

// TestGlobalProxyStore: password encrypted at rest, masked on read,
// empty-password re-save keeps it, zero proxy clears to direct.
func TestGlobalProxyStore(t *testing.T) {
	s := newTestStore(t)
	if p, mask, err := s.GlobalProxy(); err != nil || p.Enabled() || mask != "" {
		t.Fatalf("default global proxy = %+v mask %q err %v, want direct", p, mask, err)
	}
	want := mail.Proxy{Kind: mail.ProxySOCKS5, Host: "127.0.0.1", Port: 1080,
		Username: "u1", Password: "proxy-secret-1"}
	if err := s.SetGlobalProxy(want); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := s.db.QueryRow(`SELECT value FROM app_settings WHERE key='global_proxy'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "proxy-secret-1") {
		t.Fatal("global proxy password stored in plaintext")
	}
	p, mask, err := s.GlobalProxy()
	if err != nil || p.Password != "" || mask == "" || strings.Contains(mask, "proxy-secret") {
		t.Fatalf("GlobalProxy = %+v mask %q err %v", p, mask, err)
	}
	conn, err := s.GlobalProxyForConnection()
	if err != nil || conn.Password != "proxy-secret-1" {
		t.Fatalf("GlobalProxyForConnection password = %q err %v", conn.Password, err)
	}
	// Re-save with empty password (form never sees it back) keeps it.
	want.Password = ""
	want.Port = 1081
	if err := s.SetGlobalProxy(want); err != nil {
		t.Fatal(err)
	}
	conn, _ = s.GlobalProxyForConnection()
	if conn.Password != "proxy-secret-1" || conn.Port != 1081 {
		t.Fatalf("after re-save = %+v", conn)
	}
	// Clear to direct.
	if err := s.SetGlobalProxy(mail.Proxy{}); err != nil {
		t.Fatal(err)
	}
	if p, _, _ := s.GlobalProxy(); p.Enabled() {
		t.Fatalf("cleared global proxy still enabled: %+v", p)
	}
}

// TestAccountProxyStore: custom proxy round-trips masked, password
// encrypted, empty-password update keeps it, leaving custom clears.
func TestAccountProxyStore(t *testing.T) {
	s := newTestStore(t)
	settings := sampleSettings()
	settings.ProxyMode = mail.ProxyCustom
	settings.Proxy = mail.Proxy{Kind: mail.ProxyHTTP, Host: "proxy.local", Port: 8080,
		Username: "u2", Password: "proxy-secret-2"}
	account, err := s.CreateAccount(settings, "auth-code")
	if err != nil {
		t.Fatal(err)
	}
	if account.Settings.Proxy.Password != "" || account.ProxyPasswordMask == "" {
		t.Fatalf("read leaks or lacks mask: %+v mask %q", account.Settings.Proxy, account.ProxyPasswordMask)
	}
	var raw string
	if err := s.db.QueryRow(`SELECT proxy_password_encrypted FROM accounts WHERE id=?`, account.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "proxy-secret-2") {
		t.Fatal("account proxy password stored in plaintext")
	}
	if got, err := s.ProxyPassword(account.ID); err != nil || got != "proxy-secret-2" {
		t.Fatalf("ProxyPassword = %q, %v", got, err)
	}

	// Update custom endpoint, empty password keeps the stored one.
	settings.Proxy.Password = ""
	settings.Proxy.Port = 8081
	updated, err := s.UpdateAccount(account.ID, settings, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Settings.Proxy.Port != 8081 {
		t.Fatalf("port not updated: %+v", updated.Settings.Proxy)
	}
	if got, _ := s.ProxyPassword(account.ID); got != "proxy-secret-2" {
		t.Fatalf("password not kept: %q", got)
	}

	// Leaving custom mode clears endpoint and password.
	settings.ProxyMode = mail.ProxyDirect
	updated, err = s.UpdateAccount(account.ID, settings, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Settings.Proxy.Enabled() || updated.ProxyPasswordMask != "" {
		t.Fatalf("direct mode kept proxy: %+v mask %q", updated.Settings.Proxy, updated.ProxyPasswordMask)
	}
	if got, _ := s.ProxyPassword(account.ID); got != "" {
		t.Fatalf("password not cleared: %q", got)
	}
}
