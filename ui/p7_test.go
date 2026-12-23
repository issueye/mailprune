package ui

import (
	"strings"
	"testing"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestFormPortAndSecuritySelection: port parse errors surface, and
// manual STARTTLS choices reach the account input.
func TestFormPortAndSecuritySelection(t *testing.T) {
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	state := newUIState(a)
	state.presetName = "企业邮 / 手动配置"
	state.applyPreset(state.presetName)
	state.email = "user@company.example"
	state.imapHost, state.imapPort = "imap.company.example", "143"
	state.smtpHost, state.smtpPort = "smtp.company.example", "587"
	state.imapSecurity = mail.SecurityStartTLS
	state.smtpSecurity = mail.SecurityStartTLS
	input, err := state.input()
	if err != nil {
		t.Fatalf("input: %v", err)
	}
	if input.Settings.IMAPSecurity != mail.SecurityStartTLS ||
		input.Settings.SMTPSecurity != mail.SecurityStartTLS ||
		input.Settings.IMAPPort != 143 || input.Settings.SMTPPort != 587 {
		t.Fatalf("manual STARTTLS input = %+v", input.Settings)
	}
	state.imapPort = "not-a-port"
	if _, err := state.input(); err == nil || !strings.Contains(err.Error(), "IMAP 端口") {
		t.Fatalf("bad port err = %v, want surfaced IMAP port error", err)
	}
	state.imapPort = "70000"
	if _, err := state.input(); err == nil {
		t.Fatal("out-of-range port accepted")
	}
	// Gmail form requires the client_secret field to exist in state
	// wiring; the mailbox layer enforces presence.
	state.presetName = "Gmail"
	state.applyPreset(state.presetName)
	if !state.app.Mailbox.OAuthClientSecretRequired("gmail") {
		t.Fatal("gmail should require client_secret in the form")
	}
	if state.app.Mailbox.OAuthClientSecretRequired("outlook") {
		t.Fatal("outlook should not require client_secret")
	}
}
