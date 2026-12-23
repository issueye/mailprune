package ui

import (
	"testing"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestRailCollapseTogglePersist drives P15: the rail toggle shrinks
// the left rail to icons (folder names gone), persists to config,
// a fresh state restores it, and expanding brings labels back.
func TestRailCollapseTogglePersist(t *testing.T) {
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	account, err := a.Store.CreateAccount(mail.Settings{
		Email: "user@example.com", ProviderKind: "manual",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthPassword,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	seedMessage(t, a, account.ID, 1, "你好", "正文", false)

	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 820)
	tt.Frame()
	if state.railCollapsed {
		t.Fatal("rail should start expanded")
	}
	if !tt.HasText("收件箱") || !tt.HasText("收缩左栏") {
		t.Fatalf("expanded rail missing labels; texts: %v", tt.Texts())
	}

	if err := tt.Click("收缩左栏"); err != nil {
		t.Fatalf("collapse: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !state.railCollapsed {
		t.Fatal("rail did not collapse")
	}
	// Accessible labels/tooltips still name the icons; visible
	// rail text (status footer, toggle caption) is gone.
	if tt.HasText("凭据加密存于本机") || tt.HasText("收缩左栏") {
		t.Fatalf("collapsed rail still shows labels; texts: %v", tt.Texts())
	}
	if !a.Cfg.Get().RailCollapsed {
		t.Fatal("collapse not persisted to config")
	}
	if restored := newUIState(a); !restored.railCollapsed {
		t.Fatal("fresh state did not restore collapsed rail")
	}

	if err := tt.Click("展开左栏"); err != nil {
		t.Fatalf("expand: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if state.railCollapsed || a.Cfg.Get().RailCollapsed {
		t.Fatal("rail did not expand / persist expanded")
	}
	if !tt.HasText("凭据加密存于本机") || !tt.HasText("收缩左栏") {
		t.Fatalf("expanded rail missing labels; texts: %v", tt.Texts())
	}
}
