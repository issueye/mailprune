package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestAccountModalAndMoveDropdown drives P10: account card opens the
// management modal (left list / right detail), switching and closing
// work, and move-to is a dropdown pick instead of a button row.
func TestAccountModalAndMoveDropdown(t *testing.T) {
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
	if _, err := a.Store.UpsertFolder(account.ID, mail.Folder{
		Name: "Trash", Delimiter: '/', Special: mail.SpecialTrash, Selectable: true}); err != nil {
		t.Fatal(err)
	}
	seedMessage(t, a, account.ID, 1, "待移动邮件", "body", false)

	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 820)
	tt.Frame()

	// Move-to lives in the detail overflow menu (P11); picking it
	// reveals the folder dropdown, not a row of folder buttons.
	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("open overflow: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("移动到…"); err != nil {
		t.Fatalf("pick move: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("移动到") || !tt.HasText("选择文件夹") {
		t.Fatalf("move dropdown missing; texts: %v", tt.Texts())
	}
	// Simulate picking Trash in the dropdown.
	state.moveChoice = "Trash"
	tt.Frame()
	if pending, _ := a.Mailbox.PendingOpCounts(); pending != 1 {
		t.Fatalf("pending = %d, want 1 move op queued", pending)
	}
	if state.moveChoice != "" {
		t.Fatalf("moveChoice not reset: %q", state.moveChoice)
	}

	// Account card opens the modal; left list + right detail.
	if err := tt.Click("统一收件箱"); err != nil {
		t.Fatalf("open modal: %v", err)
	}
	tt.Frame()
	if !state.accountModal {
		t.Fatal("account modal did not open")
	}
	for _, want := range []string{"账号管理", "user@example.com", "添加账号", "关闭"} {
		if !tt.HasText(want) {
			t.Fatalf("modal missing %q; texts: %v", want, tt.Texts())
		}
	}
	if err := tt.Click("user@example.com"); err != nil {
		t.Fatalf("pick account: %v", err)
	}
	tt.Frame()
	for _, want := range []string{"切换到该账号", "编辑", "删除账号"} {
		if !tt.HasText(want) {
			t.Fatalf("modal detail missing %q; texts: %v", want, tt.Texts())
		}
	}
	// Delete is two-step inside the modal.
	if err := tt.Click("删除账号"); err != nil {
		t.Fatalf("delete step1: %v", err)
	}
	tt.Frame()
	if !tt.HasText("确认删除") {
		t.Fatalf("delete confirm missing; texts: %v", tt.Texts())
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("delete cancel: %v", err)
	}
	tt.Frame()
	// Close button dismisses.
	if err := tt.Click("关闭"); err != nil {
		t.Fatalf("close modal: %v", err)
	}
	tt.Frame()
	if state.accountModal {
		t.Fatal("account modal did not close")
	}
}

// TestListWidthPersistAndClamp: divider width clamps to bounds and
// persists to config; a fresh state restores it.
func TestListWidthPersistAndClamp(t *testing.T) {
	dir := t.TempDir()
	a, err := app.New(app.Options{DataDir: dir, Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	state := newUIState(a)
	if state.listWidth != defaultListWidth {
		t.Fatalf("default listWidth = %v", state.listWidth)
	}
	state.listWidth = 9999
	state.persistListWidth()
	if state.listWidth != maxListWidth {
		t.Fatalf("clamp max: %v", state.listWidth)
	}
	if got := a.Cfg.Get().ListWidth; got != maxListWidth {
		t.Fatalf("persisted listWidth = %d, want %d", got, maxListWidth)
	}
	state.listWidth = 100
	state.persistListWidth()
	if state.listWidth != minListWidth {
		t.Fatalf("clamp min: %v", state.listWidth)
	}
	a.Close()

	a2, err := app.New(app.Options{DataDir: dir, Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatalf("app.New reopen: %v", err)
	}
	t.Cleanup(a2.Close)
	if got := newUIState(a2).listWidth; got != minListWidth {
		t.Fatalf("restored listWidth = %v, want %v", got, float32(minListWidth))
	}
}

// TestNoEmojiInUISource: UI icons are SVG; no emoji runes remain in
// non-test UI sources (test fixtures excluded).
func TestNoEmojiInUISource(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range string(raw) {
			if (r >= 0x1F000 && r <= 0x1FAFF) ||
				(r >= 0x2600 && r <= 0x27BF) ||
				r == 0x2B50 || r == 0xFE0F {
				t.Fatalf("%s contains emoji/symbol rune %U", file, r)
			}
		}
	}
}
