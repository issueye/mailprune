package ui

import (
	"os"
	"strings"
	"testing"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestP16ChromeFixes pins the screenshot fixes: collapsed rail rows
// span the icon rail (centered icon group via centerRailRow), the
// header logo is the PNG bitmap (not the black-block SVG), and the
// header/rail hairline dividers exist.
func TestP16ChromeFixes(t *testing.T) {
	if logoBitmap == nil {
		t.Fatal("logo bitmap not decoded")
	}
	if w, h := gui.ImageSize(logoBitmap); w != 128 || h != 128 {
		t.Fatalf("logo bitmap = %vx%v, want 128x128 PNG", w, h)
	}

	// Source invariants (layout internals the tester can't see):
	// every rail row centers when collapsed, dividers are wired.
	centered := 0
	for _, file := range []string{"ui.go", "compose.go", "ops.go"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		centered += strings.Count(string(raw), "centerRailRow(gui.Row")
	}
	if centered < 5 {
		t.Fatalf("centerRailRow applied to %d rail rows, want >= 5", centered)
	}
	raw, err := os.ReadFile("ui.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	if !strings.Contains(src, "s.header(c, narrow)\n\t\thairline(c)") {
		t.Fatal("header bottom hairline missing")
	}
	if !strings.Contains(src, "s.rail(c, narrow || s.railCollapsed)\n\t\t\tvHairline(c)") {
		t.Fatal("rail vertical hairline missing")
	}
	if strings.Contains(src, "logoSVG") {
		t.Fatal("header still uses the SVG logo")
	}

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
	if err := tt.Click("收缩左栏"); err != nil {
		t.Fatalf("collapse: %v", err)
	}
	tt.Frame()
	// Collapsed rail is 64 wide; its rows must span it symmetrically
	// (center x = 32) so the centered icon group sits mid-rail.
	for _, label := range []string{"账号管理", "发件箱", "待同步", "展开左栏"} {
		info, ok := tt.Access(label)
		if !ok {
			t.Fatalf("collapsed rail missing %q", label)
		}
		if cx := info.Bounds.X + info.Bounds.W/2; cx < 31 || cx > 33 {
			t.Fatalf("%q row center x = %v, want ~32 (bounds %+v)", label, cx, info.Bounds)
		}
	}
}
