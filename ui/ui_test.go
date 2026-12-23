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
			DateUnixMilli: time.Now().UnixMilli(), Snippet: body, BodyText: body,
			BodyFetched: true, Seen: seen,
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

// fakeFetcherSyncer serves bodies and attachment bytes on demand.
type fakeFetcherSyncer struct{ fakeSyncer }

func (fakeFetcherSyncer) FetchBody(ctx context.Context, s mail.Settings,
	secret, folder string, uid uint32) (mail.BodyContent, []mail.Attachment, error) {
	return mail.BodyContent{Text: "按需拉取的正文"}, nil, nil
}

func (fakeFetcherSyncer) FetchAttachment(ctx context.Context, s mail.Settings,
	secret, folder string, uid uint32, partID, encoding string) ([]byte, error) {
	return []byte("PDF-BYTES"), nil
}

// TestSearchAndAttachmentSave drives P2 UI: local full-text search with
// filters, attachment download then save-copy entry.
func TestSearchAndAttachmentSave(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{},
		Syncer: fakeFetcherSyncer{}})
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
	err = a.Store.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: 3,
		Present: []mail.FlagState{{UID: 1}, {UID: 2, Seen: true}},
		New: []mail.Message{
			{UID: 1, Subject: "发布计划确认", FromName: "产品团队",
				FromAddr: "team@example.com", DateUnixMilli: time.Now().UnixMilli(),
				BodyText: "本周五下午发版", BodyFetched: true, HasAttachments: true,
				Attachments: []mail.Attachment{{PartID: "2", Filename: "清单.pdf",
					MimeType: "application/pdf", Size: 9, Encoding: "base64"}}},
			{UID: 2, Subject: "无关邮件", FromName: "Alice",
				FromAddr: "alice@example.com", DateUnixMilli: time.Now().UnixMilli(),
				BodyText: "nothing here", BodyFetched: true, Seen: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 820)
	tt.Frame()
	state.search = "下午发版"
	tt.Frame()
	if err := tt.Click("搜索"); err != nil {
		t.Fatalf("search click: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("发布计划确认") || tt.HasText("无关邮件") {
		t.Fatalf("search results wrong; texts: %v", tt.Texts())
	}
	if err := tt.Click("全部"); err != nil { // attachment filter toggle
		t.Fatalf("filter click: %v", err)
	}
	tt.Frame()
	if !tt.HasText("有附件 ✓") || !tt.HasText("发布计划确认") {
		t.Fatalf("filtered results wrong; texts: %v", tt.Texts())
	}

	// Attachment card: download, then save copy appears.
	if err := tt.Click("发布计划确认"); err != nil {
		t.Fatalf("select: %v", err)
	}
	tt.Frame()
	if !tt.HasText("清单.pdf") && !strings.Contains(strings.Join(tt.Texts(), " "), "清单.pdf") {
		t.Fatalf("attachment card missing; texts: %v", tt.Texts())
	}
	if err := tt.Click("下载"); err != nil {
		t.Fatalf("download click: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("保存副本"); err != nil {
		t.Fatalf("save click: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !strings.Contains(state.note, "已保存到") {
		t.Fatalf("note = %q, want saved path", state.note)
	}
}
