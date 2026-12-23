package ui

import (
	"slices"
	"testing"
	"time"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestP19ListHeaderContextMenuDeleteModal pins the screenshot fixes:
// list title and count on separate rows, right-click menu on message
// rows (single + checked-set semantics), and delete confirmation as
// a modal for detail/bulk/context paths.
func TestP19ListHeaderContextMenuDeleteModal(t *testing.T) {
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
		Name: "项目", Delimiter: '/', Special: mail.SpecialNone, Selectable: true}); err != nil {
		t.Fatal(err)
	}
	folder, err := a.Store.UpsertFolder(account.ID, mail.Folder{
		Name: "INBOX", Delimiter: '/', Special: mail.SpecialInbox, Selectable: true})
	if err != nil {
		t.Fatal(err)
	}
	var present []mail.FlagState
	var msgs []mail.Message
	for i, subject := range []string{"第一封", "第二封", "第三封", "第四封"} {
		uid := uint32(i + 1)
		present = append(present, mail.FlagState{UID: uid})
		msgs = append(msgs, mail.Message{
			UID: uid, Subject: subject, FromName: "Alice",
			FromAddr: "alice@example.com", DateUnixMilli: time.Now().UnixMilli(),
			Snippet: "正文" + subject, BodyText: "正文" + subject, BodyFetched: true,
		})
	}
	if err := a.Store.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: 5,
		Present: present, New: msgs,
	}); err != nil {
		t.Fatal(err)
	}

	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 820)
	tt.Frame()

	// 1) Header: full title on row one, count meta below it.
	// The rail has a same-named row; the list title is the one in
	// the middle pane (x past the 190px rail).
	var title gui.AccessInfo
	ok := false
	for _, info := range tt.AccessAll() {
		if info.Name == "统一收件箱" && info.Bounds.X > 200 {
			title, ok = info, true
		}
	}
	if !ok {
		t.Fatalf("list title missing; texts: %v", tt.Texts())
	}
	count, ok := tt.Access("4 封")
	if !ok {
		t.Fatalf("count label missing; texts: %v", tt.Texts())
	}
	if title.Bounds.Y+title.Bounds.H > count.Bounds.Y+1 {
		t.Fatalf("title %+v and count %+v share a row, want stacked",
			title.Bounds, count.Bounds)
	}

	pending := func() int {
		n, _ := a.Mailbox.PendingOpCounts()
		return n
	}

	// 2) Right-click selects the message and opens the menu.
	if err := tt.RightClick("第三封"); err != nil {
		t.Fatalf("right click: %v", err)
	}
	tt.Frame()
	var thirdID int64
	for _, m := range state.messages {
		if m.Message.Subject == "第三封" {
			thirdID = m.ID
		}
	}
	if state.selectedMsg != thirdID {
		t.Fatalf("right-click selected %d, want 第三封 %d; menu %v; texts %v", state.selectedMsg, thirdID, tt.Menu(), tt.Texts())
	}
	menu := tt.Menu()
	for _, want := range []string{"回复", "标为已读", "星标", "归档", "移动到", "删除"} {
		if !slices.Contains(menu, want) {
			t.Fatalf("context menu %v missing %q", menu, want)
		}
	}
	before := pending()
	if err := tt.ChooseMenuItem("标为已读"); err != nil {
		t.Fatalf("choose mark seen: %v", err)
	}
	tt.Frame()
	if pending() != before+1 {
		t.Fatalf("pending = %d, want %d after context mark-seen", pending(), before+1)
	}

	// Move via submenu.
	if err := tt.RightClick("第三封"); err != nil {
		t.Fatalf("right click again: %v", err)
	}
	tt.Frame()
	if !slices.Contains(tt.Menu(), "标为未读") {
		t.Fatalf("menu after mark-seen = %v, want 标为未读", tt.Menu())
	}
	if err := tt.ChooseMenuItem("移动到", "项目"); err != nil {
		t.Fatalf("choose move submenu: %v", err)
	}
	tt.Frame()
	if tt.HasText("第三封") {
		t.Fatalf("moved row still listed; texts: %v", tt.Texts())
	}

	// 3) Context delete opens the modal; cancel keeps the mail,
	// confirm deletes it.
	if err := tt.RightClick("第二封"); err != nil {
		t.Fatalf("right click 第二封: %v", err)
	}
	tt.Frame()
	if err := tt.ChooseMenuItem("删除"); err != nil {
		t.Fatalf("choose delete: %v", err)
	}
	tt.Frame()
	if !tt.HasText("删除邮件") || !tt.HasText("将 1 封邮件移到垃圾箱，联网后同步到服务器。") {
		t.Fatalf("delete modal missing; texts: %v", tt.Texts())
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("cancel delete: %v", err)
	}
	tt.Frame()
	if tt.HasText("删除邮件") || !tt.HasText("第二封") {
		t.Fatalf("cancel should close modal and keep mail; texts: %v", tt.Texts())
	}
	if err := tt.RightClick("第二封"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.ChooseMenuItem("删除"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("确认删除"); err != nil {
		t.Fatalf("confirm delete: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if tt.HasText("第二封") {
		t.Fatalf("deleted row still listed; texts: %v", tt.Texts())
	}

	// Detail delete also lands in the modal (not inline).
	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("detail menu: %v", err)
	}
	tt.Frame()
	if err := tt.Click("删除"); err != nil {
		t.Fatalf("detail delete: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("删除邮件") {
		t.Fatalf("detail delete modal missing; texts: %v", tt.Texts())
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()

	// Multi-select: right-click inside the checked set acts on the
	// set; bulk delete confirms in the same modal.
	if err := tt.Click("多选"); err != nil {
		t.Fatalf("multi: %v", err)
	}
	tt.Frame()
	if err := tt.Click("第一封"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("第四封"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.RightClick("第一封"); err != nil {
		t.Fatalf("right click checked: %v", err)
	}
	tt.Frame()
	menu = tt.Menu()
	for _, want := range []string{"标为已读", "标为未读", "归档所选", "删除所选"} {
		if !slices.Contains(menu, want) {
			t.Fatalf("set context menu %v missing %q", menu, want)
		}
	}
	if err := tt.ChooseMenuItem("回复"); err == nil {
		t.Fatal("reply should be disabled for a checked set")
	}
	tt.CloseMenu()
	tt.Frame()
	if err := tt.Click("批量操作"); err != nil {
		t.Fatalf("bulk menu: %v", err)
	}
	tt.Frame()
	if err := tt.Click("删除所选"); err != nil {
		t.Fatalf("bulk delete: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("将 2 封邮件移到垃圾箱，联网后同步到服务器。") {
		t.Fatalf("bulk delete modal missing count; texts: %v", tt.Texts())
	}
	if err := tt.Click("确认删除"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if tt.HasText("第一封") || tt.HasText("第四封") {
		t.Fatalf("bulk-deleted rows still listed; texts: %v", tt.Texts())
	}
}
