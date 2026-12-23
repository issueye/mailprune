package ui

import (
	"context"
	"io"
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

	// Switch to the Gmail account via the account modal: open it,
	// pick the account in the left column, switch from the right.
	if err := tt.Click("统一收件箱"); err != nil {
		t.Fatalf("open account modal: %v", err)
	}
	tt.Frame()
	if !state.accountModal || !tt.HasText("账号管理") {
		t.Fatalf("account modal missing; texts: %v", tt.Texts())
	}
	if err := tt.Click("user@gmail.com"); err != nil {
		t.Fatalf("pick account: %v", err)
	}
	tt.Frame()
	if err := tt.Click("切换到该账号"); err != nil {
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
	secret, folder string, uid uint32, partID, encoding string, w io.Writer) (int64, error) {
	n, err := w.Write([]byte("PDF-BYTES"))
	return int64(n), err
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
	if !tt.HasText("有附件（已选）") || !tt.HasText("发布计划确认") {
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

// fakeSenderSyncer records sends/appends for compose tests.
type fakeSenderSyncer struct {
	fakeFetcherSyncer
	sent     []string
	appended []string
}

func (f *fakeSenderSyncer) Send(ctx context.Context, s mail.Settings,
	secret, from string, rcpts []string, raw []byte) error {
	f.sent = append(f.sent, from+" -> "+strings.Join(rcpts, ","))
	return nil
}

func (f *fakeSenderSyncer) Append(ctx context.Context, s mail.Settings,
	secret, folder string, flags []string, raw []byte) (uint32, error) {
	f.appended = append(f.appended, folder)
	return uint32(len(f.appended)), nil
}

func (f *fakeSenderSyncer) DeleteMessage(ctx context.Context, s mail.Settings,
	secret, folder string, uid uint32) error {
	return nil
}

// TestComposeSendAndReply drives P3 UI: write mail from the header,
// send it, then reply to a seeded message and send the reply.
func TestComposeSendAndReply(t *testing.T) {
	syncer := &fakeSenderSyncer{}
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{},
		Syncer: syncer})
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
	seedMessage(t, a, account.ID, 1, "原始主题", "original body", true)

	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 900)
	tt.Frame()
	if err := tt.Click("写邮件"); err != nil {
		t.Fatalf("open compose: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{"发件人", "收件人", "抄送", "密送", "主题", "正文", "存草稿", "发送"} {
		if !tt.HasText(want) {
			t.Fatalf("compose missing %q; texts: %v", want, tt.Texts())
		}
	}
	if state.cFromEmail != "user@example.com" {
		t.Fatalf("from = %q", state.cFromEmail)
	}
	state.cTo = "alice@example.com"
	state.cSubject = "你好"
	state.cBody = "正文内容"
	tt.Frame()
	if err := tt.Click("发送"); err != nil {
		t.Fatalf("send click: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if state.composeOpen {
		t.Fatal("compose still open after send")
	}
	if len(syncer.sent) != 1 || !strings.Contains(syncer.sent[0], "alice@example.com") {
		t.Fatalf("sent = %v", syncer.sent)
	}
	if !strings.Contains(state.note, "已发送") {
		t.Fatalf("note = %q", state.note)
	}

	// Reply to the seeded message.
	if err := tt.Click("原始主题"); err != nil {
		t.Fatalf("select: %v", err)
	}
	tt.Frame()
	if err := tt.Click("回复"); err != nil {
		t.Fatalf("reply click: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !state.composeOpen || state.cSubject != "Re: 原始主题" ||
		!strings.Contains(state.cTo, "alice@example.com") ||
		!strings.Contains(state.cBody, "> original body") {
		t.Fatalf("reply compose = open %v to %q subject %q body %q",
			state.composeOpen, state.cTo, state.cSubject, state.cBody)
	}
	if err := tt.Click("发送"); err != nil {
		t.Fatalf("reply send: %v", err)
	}
	tt.Frame()
	if len(syncer.sent) != 2 {
		t.Fatalf("sent after reply = %v", syncer.sent)
	}
	// Outbox rail entry exists and is empty after successful sends.
	if err := tt.Click("发件箱"); err != nil {
		t.Fatalf("outbox click: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("发件箱是空的") {
		t.Fatalf("outbox empty state missing; texts: %v", tt.Texts())
	}
}

// TestOfflineOpsUI drives P4 UI: detail mark-seen/star/delete queue
// pending ops, the pending pane shows them honestly, and multi-select
// bulk archive removes rows optimistically.
func TestOfflineOpsUI(t *testing.T) {
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	account, err := a.Store.CreateAccount(mail.Settings{
		Email: "user@example.com", IMAPHost: "imap.example.com", IMAPPort: 993,
		IMAPSecurity: mail.SecurityTLS, SMTPHost: "smtp.example.com", SMTPPort: 465,
		SMTPSecurity: mail.SecurityTLS, AuthKind: mail.AuthPassword,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []mail.Folder{
		{Name: "Trash", Delimiter: '/', Special: mail.SpecialTrash, Selectable: true},
		{Name: "Archive", Delimiter: '/', Special: mail.SpecialArchive, Selectable: true},
	} {
		if _, err := a.Store.UpsertFolder(account.ID, f); err != nil {
			t.Fatal(err)
		}
	}
	folder, err := a.Store.UpsertFolder(account.ID, mail.Folder{
		Name: "INBOX", Delimiter: '/', Special: mail.SpecialInbox, Selectable: true})
	if err != nil {
		t.Fatal(err)
	}
	var present []mail.FlagState
	var msgs []mail.Message
	for i, subject := range []string{"第一封", "第二封", "第三封"} {
		uid := uint32(i + 1)
		present = append(present, mail.FlagState{UID: uid})
		msgs = append(msgs, mail.Message{
			UID: uid, Subject: subject, FromName: "Alice",
			FromAddr: "alice@example.com", DateUnixMilli: time.Now().UnixMilli(),
			Snippet: "正文" + subject, BodyText: "正文" + subject, BodyFetched: true,
		})
	}
	if err := a.Store.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: 4,
		Present: present, New: msgs,
	}); err != nil {
		t.Fatal(err)
	}

	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 820)
	tt.Frame()
	if err := tt.Click("第一封"); err != nil {
		t.Fatalf("select: %v", err)
	}
	tt.Frame()
	if err := tt.Click("标为已读"); err != nil {
		t.Fatalf("mark seen: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("星标"); err != nil {
		t.Fatalf("star: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	// Star is an SVG icon now; the detail toggle flips to 取消星标.
	if !tt.HasText("取消星标") || state.detail == nil || !state.detail.Message.Flagged {
		t.Fatalf("star not applied; texts: %v", tt.Texts())
	}
	if pending, conflict := a.Mailbox.PendingOpCounts(); pending != 2 || conflict != 0 {
		t.Fatalf("pending=%d conflict=%d, want 2/0", pending, conflict)
	}

	// Pending pane shows both queued ops with honest state.
	if err := tt.Click("待同步"); err != nil {
		t.Fatalf("open pending: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	joined := strings.Join(tt.Texts(), " ")
	if !strings.Contains(joined, "标为已读 · 第一封") ||
		!strings.Contains(joined, "星标 · 第一封") {
		t.Fatalf("pending pane missing ops; texts: %v", tt.Texts())
	}
	state.selectView(0)
	tt.Frame()

	// Multi-select bulk archive removes both rows optimistically.
	if err := tt.Click("多选"); err != nil {
		t.Fatalf("multi: %v", err)
	}
	tt.Frame()
	if err := tt.Click("第二封"); err != nil {
		t.Fatalf("check 2: %v", err)
	}
	tt.Frame()
	if err := tt.Click("第三封"); err != nil {
		t.Fatalf("check 3: %v", err)
	}
	tt.Frame()
	if !tt.HasText("已选 2 封") {
		t.Fatalf("bulk count missing; texts: %v", tt.Texts())
	}
	if err := tt.Click("批量操作"); err != nil {
		t.Fatalf("bulk menu: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("归档所选"); err != nil {
		t.Fatalf("bulk archive: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if tt.HasText("第二封") || tt.HasText("第三封") {
		t.Fatalf("archived rows still listed; texts: %v", tt.Texts())
	}
	if pending, _ := a.Mailbox.PendingOpCounts(); pending != 4 {
		t.Fatalf("pending = %d, want 4", pending)
	}

	// Detail delete is two-step and queues a trash move.
	if err := tt.Click("退出多选"); err != nil {
		t.Fatalf("exit multi: %v", err)
	}
	tt.Frame()
	if err := tt.Click("第一封"); err != nil {
		t.Fatalf("reselect: %v", err)
	}
	tt.Frame()
	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("detail menu: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("删除"); err != nil {
		t.Fatalf("delete: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("确认删除"); err != nil {
		t.Fatalf("confirm delete: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if tt.HasText("★ 第一封") {
		t.Fatalf("deleted row still listed; texts: %v", tt.Texts())
	}
	if pending, _ := a.Mailbox.PendingOpCounts(); pending != 5 {
		t.Fatalf("pending = %d, want 5", pending)
	}
}

// TestOAuthEntryAndNotificationToggle: Gmail preset shows the OAuth
// client_id entry, QQ does not; the header toggle flips and persists
// the notification switch.
func TestOAuthEntryAndNotificationToggle(t *testing.T) {
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 820)
	tt.Frame()
	if err := tt.Click("添加账号"); err != nil {
		t.Fatalf("open form: %v", err)
	}
	tt.Frame()
	// Default preset is Gmail: OAuth entry visible.
	for _, want := range []string{"OAuth client_id（自备，注册方法见 README）", "OAuth 登录并保存"} {
		if !tt.HasText(want) {
			t.Fatalf("gmail form missing %q; texts: %v", want, tt.Texts())
		}
	}
	// QQ preset: no OAuth entry.
	state.presetName = "QQ 邮箱"
	state.applyPreset(state.presetName)
	tt.Frame()
	if tt.HasText("OAuth 登录并保存") {
		t.Fatalf("qq form should not offer OAuth; texts: %v", tt.Texts())
	}
	// Notification toggle in the header.
	if !a.Mailbox.NotifyPrefs.Enabled {
		t.Fatal("notifications should default on")
	}
	if err := tt.Click("更多设置"); err != nil {
		t.Fatalf("settings menu: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("通知开"); err != nil {
		t.Fatalf("toggle off: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if a.Mailbox.NotifyPrefs.Enabled || a.Cfg.Get().NotificationsEnabled() {
		t.Fatal("toggle off did not persist")
	}
	if err := tt.Click("更多设置"); err != nil {
		t.Fatalf("settings menu 2: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click("通知关"); err != nil {
		t.Fatalf("toggle on: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !a.Mailbox.NotifyPrefs.Enabled || !a.Cfg.Get().NotificationsEnabled() {
		t.Fatal("toggle on did not persist")
	}
}
