package ui

import (
	"context"
	"strings"
	"testing"
	"time"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

type fakeTester struct{}

func (fakeTester) TestIMAP(ctx context.Context, s mail.Settings, secret string) ([]mail.Folder, error) {
	return []mail.Folder{
		{Name: "INBOX", Delimiter: '/', Special: mail.SpecialInbox, Selectable: true},
		{Name: "Sent", Delimiter: '/', Special: mail.SpecialSent, Selectable: true},
	}, nil
}

func (fakeTester) TestSMTP(ctx context.Context, s mail.Settings, secret string) error { return nil }

type fakeSyncer struct{}

func (fakeSyncer) Sync(ctx context.Context, s mail.Settings, secret string,
	cursors map[string]mail.FolderCursor) (mail.SyncResult, error) {
	return mail.SyncResult{}, nil
}

func (fakeSyncer) Watch(ctx context.Context, s mail.Settings, secret string, notify func()) error {
	<-ctx.Done()
	return ctx.Err()
}

func seedMessage(t *testing.T, a *app.App, accountID int64, uid uint32, subject, body string, seen bool) {
	t.Helper()
	folder, err := a.Store.UpsertFolder(accountID, mail.Folder{
		Name: "INBOX", Delimiter: '/', Special: mail.SpecialInbox, Selectable: true})
	if err != nil {
		t.Fatal(err)
	}
	err = a.Store.ApplyFolderSync(accountID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: uid + 1,
		Present: []mail.FlagState{{UID: uid, Seen: seen}},
		New: []mail.Message{{
			UID: uid, Subject: subject, FromName: "Alice", FromAddr: "alice@example.com",
			DateUnixMilli: time.Now().UnixMilli(), Snippet: body, BodyText: body, Seen: seen,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestThreePaneMultiAccount drives the P1 acceptance path: empty state,
// add account via the form, seed a second account, unified inbox shows
// both with domain labels, selecting a message shows its body, and
// switching accounts filters the list.
func TestThreePaneMultiAccount(t *testing.T) {
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 820)
	tt.Frame()
	if !tt.HasText("还没有账号") {
		t.Fatalf("empty state missing; texts: %v", tt.Texts())
	}
	if err := tt.Click("添加账号"); err != nil {
		t.Fatalf("open form: %v", err)
	}
	tt.Frame()
	for _, want := range []string{"服务商", "邮箱地址", "密码 / 授权码", "连接测试", "测试并保存"} {
		if !tt.HasText(want) {
			t.Fatalf("form missing %q; texts: %v", want, tt.Texts())
		}
	}

	state.presetName = "QQ 邮箱"
	state.applyPreset(state.presetName)
	state.email = "user@qq.com"
	state.secret = "auth-code-1234"
	tt.Frame()
	if err := tt.Click("连接测试"); err != nil {
		t.Fatalf("test connection: %v", err)
	}
	tt.Frame()
	if !tt.HasText("连接成功，共 2 个文件夹") || !tt.HasText("INBOX（inbox）") {
		t.Fatalf("folder list missing; texts: %v", tt.Texts())
	}
	if err := tt.Click("测试并保存"); err != nil {
		t.Fatalf("save: %v", err)
	}
	tt.Frame()
	if tt.HasText("auth-code-1234") {
		t.Fatal("secret leaked into the UI")
	}
	if len(state.accounts) != 1 {
		t.Fatalf("accounts = %d, want 1", len(state.accounts))
	}
	qqID := state.accounts[0].Account.ID

	// Second account + seeded mail in both.
	second, err := a.Store.CreateAccount(mail.Settings{
		Email: "user@gmail.com", ProviderKind: "gmail",
		IMAPHost: "imap.gmail.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.gmail.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthAppPassword,
	}, "secret-2")
	if err != nil {
		t.Fatal(err)
	}
	seedMessage(t, a, qqID, 1, "QQ 邮件主题", "qq body text", false)
	seedMessage(t, a, second.ID, 1, "Gmail 邮件主题", "gmail body text", true)

	state.selectView(0) // unified
	tt.Frame()
	for _, want := range []string{"统一收件箱", "QQ 邮件主题", "Gmail 邮件主题"} {
		if !tt.HasText(want) {
			t.Fatalf("unified missing %q; texts: %v", want, tt.Texts())
		}
	}
	joined := strings.Join(tt.Texts(), " ")
	if !strings.Contains(joined, "[qq.com]") || !strings.Contains(joined, "[gmail.com]") {
		t.Fatalf("domain labels missing; texts: %v", tt.Texts())
	}

	// Select the QQ message: detail shows body + recipient account.
	if err := tt.Click("QQ 邮件主题"); err != nil {
		t.Fatalf("select message: %v", err)
	}
	tt.Frame()
	if !tt.HasText("qq body text") {
		t.Fatalf("detail body missing; texts: %v", tt.Texts())
	}
	joined = strings.Join(tt.Texts(), " ")
	if !strings.Contains(joined, "收至 user@qq.com") {
		t.Fatalf("recipient label missing; texts: %v", tt.Texts())
	}

	// Switch to the Gmail account via the switcher.
	if err := tt.Click("统一收件箱"); err != nil {
		t.Fatalf("open switcher: %v", err)
	}
	tt.Frame()
	if err := tt.Click("user@gmail.com"); err != nil {
		t.Fatalf("switch account: %v", err)
	}
	tt.Frame()
	if state.viewAccountID != second.ID {
		t.Fatalf("viewAccountID = %d, want %d", state.viewAccountID, second.ID)
	}
	if tt.HasText("QQ 邮件主题") || !tt.HasText("Gmail 邮件主题") {
		t.Fatalf("single-account list wrong; texts: %v", tt.Texts())
	}
}
