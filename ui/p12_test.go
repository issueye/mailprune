package ui

import (
	"context"
	"strings"
	"testing"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestComposeModalOpenConfirmSend drives P12: compose opens as a
// centered modal, closing with unsaved edits asks first (button and
// backdrop paths), saving closes, and reply opens the same modal and
// sending closes it.
func TestComposeModalOpenConfirmSend(t *testing.T) {
	syncer := &fakeSenderSyncer{}
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{}, Syncer: syncer})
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

	// 写邮件 opens the modal, not a bottom panel.
	if err := tt.Click("写邮件"); err != nil {
		t.Fatalf("open compose: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !state.composeOpen || !state.composeModal {
		t.Fatal("compose modal did not open")
	}
	for _, want := range []string{"写邮件", "发件人", "收件人", "抄送", "密送", "主题", "正文", "存草稿", "发送", "关闭"} {
		if !tt.HasText(want) {
			t.Fatalf("compose modal missing %q; texts: %v", want, tt.Texts())
		}
	}

	// Dirty close asks first; 继续编辑 keeps editing.
	state.cTo = "alice@example.com"
	state.cSubject = "草稿主题"
	state.cBody = "未保存正文"
	tt.Frame()
	if err := tt.Click("关闭"); err != nil {
		t.Fatalf("close dirty: %v", err)
	}
	tt.Frame()
	if !state.composeOpen || !state.cConfirmClose {
		t.Fatal("dirty close did not ask for confirmation")
	}
	for _, want := range []string{"有未保存的修改，关闭前如何处理？", "保存草稿并关闭", "放弃修改", "继续编辑"} {
		if !tt.HasText(want) {
			t.Fatalf("close confirm missing %q; texts: %v", want, tt.Texts())
		}
	}
	if err := tt.Click("继续编辑"); err != nil {
		t.Fatalf("keep editing: %v", err)
	}
	tt.Frame()
	if state.cConfirmClose || !state.composeOpen {
		t.Fatal("继续编辑 should dismiss confirm and stay open")
	}

	// Backdrop/Esc dismissal (modal flag flipped by gui.Modal) goes
	// through the same confirmation instead of dropping edits.
	state.composeModal = false
	tt.Frame()
	if !state.composeOpen || !state.composeModal || !state.cConfirmClose {
		t.Fatal("backdrop dismissal bypassed close confirmation")
	}
	if err := tt.Click("保存草稿并关闭"); err != nil {
		t.Fatalf("save and close: %v", err)
	}
	tt.Frame()
	if state.composeOpen || state.composeModal {
		t.Fatal("compose modal did not close after saving draft")
	}
	if drafts, _ := a.Mailbox.Drafts(context.Background(), account.ID); len(drafts) != 1 {
		t.Fatalf("drafts = %+v, want the saved one", drafts)
	}

	// Reply opens the same modal from the message's account;
	// sending closes it and queues exactly once.
	if err := tt.Click("回复"); err != nil {
		t.Fatalf("open reply: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !state.composeOpen || !state.composeModal {
		t.Fatal("reply did not open compose modal")
	}
	if !strings.Contains(state.cTo, "alice@example.com") || state.cFromEmail != "user@example.com" {
		t.Fatalf("reply addressing: to=%q from=%q", state.cTo, state.cFromEmail)
	}
	if err := tt.Click("发送"); err != nil {
		t.Fatalf("send reply: %v", err)
	}
	tt.Frame()
	if state.composeOpen || state.composeModal {
		t.Fatal("compose modal did not close after send")
	}
	if len(syncer.sent) != 1 {
		t.Fatalf("sent = %v, want exactly one", syncer.sent)
	}
}
