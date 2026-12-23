package ui

import (
	"context"
	"testing"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestBadgeRefreshMoments: the unread badge refreshes on startup
// refresh, after reading, after deleting, and on a background
// state change (which also reloads the list without manual action).
func TestBadgeRefreshMoments(t *testing.T) {
	a, err := app.New(app.Options{DataDir: t.TempDir(),
		Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatal(err)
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
	seedBatch(t, a, account.ID, 2)

	state := newUIState(a)
	badge := -1
	state.badgeFn = func(n int) { badge = n }
	state.refresh() // startup moment
	if badge != 2 {
		t.Fatalf("badge after refresh = %d, want 2", badge)
	}
	if len(state.messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(state.messages))
	}
	// Read one.
	var firstID int64
	for _, m := range state.messages {
		if m.Message.Subject == "first" {
			firstID = m.ID
		}
	}
	state.doOp("已标已读", func() error {
		return a.Mailbox.MarkSeen(context.Background(), []int64{firstID}, true)
	})
	if badge != 1 {
		t.Fatalf("badge after read = %d, want 1", badge)
	}
	// Background sync lands a third message: the state callback
	// reloads the list and badge with no manual refresh.
	seedBatch(t, a, account.ID, 3)
	if a.Mailbox.OnStateChanged == nil {
		t.Fatal("OnStateChanged not wired")
	}
	a.Mailbox.OnStateChanged(account.ID)
	if len(state.messages) != 3 || badge != 2 {
		t.Fatalf("after background change messages=%d badge=%d, want 3/2",
			len(state.messages), badge)
	}
	// Delete the unread ones: badge drains.
	var unread []int64
	for _, m := range state.messages {
		if !m.Message.Seen {
			unread = append(unread, m.ID)
		}
	}
	state.doOp("已删除", func() error {
		return a.Mailbox.DeleteMessages(context.Background(), unread)
	})
	if badge != 0 {
		t.Fatalf("badge after delete = %d, want 0", badge)
	}
}

// seedBatch applies one folder sync holding uids 1..n, all unread
// (a sync's Present set replaces the folder, so seeding one by one
// would delete the earlier messages).
func seedBatch(t *testing.T, a *app.App, accountID int64, n uint32) {
	t.Helper()
	folder, err := a.Store.UpsertFolder(accountID, mail.Folder{
		Name: "INBOX", Delimiter: '/', Special: mail.SpecialInbox, Selectable: true})
	if err != nil {
		t.Fatal(err)
	}
	subjects := []string{"first", "second", "third"}
	var present []mail.FlagState
	var fresh []mail.Message
	for uid := uint32(1); uid <= n; uid++ {
		present = append(present, mail.FlagState{UID: uid})
		fresh = append(fresh, mail.Message{
			UID: uid, Subject: subjects[uid-1],
			FromName: "Alice", FromAddr: "alice@example.com",
			DateUnixMilli: int64(uid), Snippet: "body",
			BodyText: "body", BodyFetched: true,
		})
	}
	if err := a.Store.ApplyFolderSync(accountID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: n + 1,
		Present: present, New: fresh,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestQuietHoursTogglePersists: quiet hours default on, the UI
// toggle flips prefs and persists to config.
func TestQuietHoursTogglePersists(t *testing.T) {
	a, err := app.New(app.Options{DataDir: t.TempDir(),
		Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	state := newUIState(a)
	if !a.Mailbox.NotifyPrefs.QuietHours {
		t.Fatal("quiet hours should default on")
	}
	state.toggleQuietHours()
	if a.Mailbox.NotifyPrefs.QuietHours ||
		a.Cfg.Get().QuietHoursEnabled() {
		t.Fatal("toggle off not applied/persisted")
	}
	state.toggleQuietHours()
	if !a.Mailbox.NotifyPrefs.QuietHours || !a.Cfg.Get().QuietHoursEnabled() {
		t.Fatal("toggle on not applied/persisted")
	}
}
