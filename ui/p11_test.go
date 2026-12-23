package ui

import (
	"strings"
	"testing"
	"time"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestP11ChromeOverflowAndTray: self-drawn title bar controls, the
// detail overflow menu, plain-text fallback when no WebView, tray
// menu construction and the polished account modal sections.
func TestP11ChromeOverflowAndTray(t *testing.T) {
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
	folder, err := a.Store.UpsertFolder(account.ID, mail.Folder{
		Name: "INBOX", Delimiter: '/', Special: mail.SpecialInbox, Selectable: true})
	if err != nil {
		t.Fatal(err)
	}
	msg := mail.Message{UID: 1, Subject: "HTML 邮件", FromName: "Alice",
		FromAddr: "alice@example.com", DateUnixMilli: time.Now().UnixMilli(),
		Snippet: "正文", BodyText: "正文纯文本", BodyHTML: "<p>正文<b>富文本</b></p>",
		BodyFetched: true}
	if err := a.Store.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: 2,
		Present: []mail.FlagState{{UID: 1}}, New: []mail.Message{msg},
	}); err != nil {
		t.Fatal(err)
	}

	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 820)
	tt.Frame()
	// Self-drawn title bar: window controls present, no native header.
	for _, want := range []string{"最小化", "最大化", "关闭窗口", "更多设置", "写邮件"} {
		if !tt.HasText(want) {
			t.Fatalf("title bar missing %q; texts: %v", want, tt.Texts())
		}
	}
	if err := tt.Click("HTML 邮件"); err != nil {
		t.Fatalf("select: %v", err)
	}
	tt.Frame()
	// No WebView in tests: plain-text fallback with a clear note.
	if !tt.HasText("正文纯文本") || !strings.Contains(strings.Join(tt.Texts(), " "), "WebView 不可用") {
		t.Fatalf("plain fallback missing; texts: %v", tt.Texts())
	}
	// Overflow menu carries the secondary actions.
	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("overflow: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{"全部回复", "转发", "归档", "纯文本视图", "删除"} {
		if !tt.HasText(want) {
			t.Fatalf("overflow menu missing %q; texts: %v", want, tt.Texts())
		}
	}
	if err := tt.Click("纯文本视图"); err != nil {
		t.Fatalf("plain toggle: %v", err)
	}
	tt.Frame()
	if !state.plainText {
		t.Fatal("plainText toggle not applied")
	}
	// Tray menu construction + unread label follow the badge.
	menu := state.trayMenu()
	if menu == nil || state.trayUnreadItem == nil {
		t.Fatal("tray menu not constructed")
	}
	if state.trayUnreadLabel() != "未读 1 封" {
		t.Fatalf("tray unread label = %q", state.trayUnreadLabel())
	}
	if len(trayIconPNG()) == 0 {
		t.Fatal("tray icon empty")
	}
	// Account modal: grouped right column.
	if err := tt.Click("统一收件箱"); err != nil {
		t.Fatalf("open modal: %v", err)
	}
	tt.Frame()
	if err := tt.Click("user@example.com"); err != nil {
		t.Fatalf("pick account: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{"状态", "服务器", "危险区", "删除账号"} {
		if !tt.HasText(want) {
			t.Fatalf("modal missing %q; texts: %v", want, tt.Texts())
		}
	}
}
