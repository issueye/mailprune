package mailbox

import (
	"context"
	"errors"
	"testing"

	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/secretbox"
	"github.com/learningdog1/mailprune/internal/store"
)

type fakeSyncer struct {
	results []mail.SyncResult
	err     error
	calls   int
}

func (f *fakeSyncer) Sync(ctx context.Context, s mail.Settings, secret string,
	cursors map[string]mail.FolderCursor) (mail.SyncResult, error) {
	if f.err != nil {
		return mail.SyncResult{}, f.err
	}
	result := f.results[f.calls]
	f.calls++
	return result, nil
}

func (f *fakeSyncer) Watch(ctx context.Context, s mail.Settings, secret string, notify func()) error {
	<-ctx.Done()
	return ctx.Err()
}

func inboxSync(present []mail.FlagState, newMsgs ...mail.Message) mail.SyncResult {
	return mail.SyncResult{Folders: []mail.FolderSync{{
		Folder:      mail.Folder{Name: "INBOX", Delimiter: '/', Special: mail.SpecialInbox, Selectable: true},
		UIDValidity: 42, UIDNext: 10, Present: present, New: newMsgs,
	}}}
}

// TestSyncAccountReconcilesStore: messages land, unread counts, second
// sync deletes vanished and flips flags, failure status stays honest.
func TestSyncAccountReconcilesStore(t *testing.T) {
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	account, err := st.CreateAccount(mail.Settings{
		Email: "user@example.com", ProviderKind: "manual",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthPassword,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	syncer := &fakeSyncer{results: []mail.SyncResult{
		inboxSync(
			[]mail.FlagState{{UID: 1}, {UID: 2, Seen: true}},
			mail.Message{UID: 1, Subject: "One", FromAddr: "a@example.com", DateUnixMilli: 1000, BodyText: "one"},
			mail.Message{UID: 2, Subject: "Two", FromAddr: "b@example.com", DateUnixMilli: 2000, Seen: true, BodyText: "two"},
		),
		inboxSync([]mail.FlagState{{UID: 2, Seen: false, Flagged: true}}),
	}}
	svc := New(st, &fakeTester{}, syncer, logging.Discard())
	ctx := context.Background()

	if err := svc.SyncAccount(ctx, account.ID); err != nil {
		t.Fatalf("SyncAccount: %v", err)
	}
	views, err := svc.Accounts(ctx)
	if err != nil || len(views) != 1 || views[0].Unread != 1 || views[0].Color == "" {
		t.Fatalf("views = %+v, %v", views, err)
	}
	if views[0].Status.State != SyncOK {
		t.Fatalf("status = %+v", views[0].Status)
	}
	messages, err := svc.Messages(ctx, 0, 0, mail.SpecialInbox)
	if err != nil || len(messages) != 2 || messages[0].Message.Subject != "Two" {
		t.Fatalf("unified messages = %+v, %v", messages, err)
	}
	if messages[0].AccountEmail != "user@example.com" {
		t.Fatalf("account label = %q", messages[0].AccountEmail)
	}

	// Second sync: uid 1 vanished, uid 2 back to unread + flagged.
	if err := svc.SyncAccount(ctx, account.ID); err != nil {
		t.Fatalf("second SyncAccount: %v", err)
	}
	messages, _ = svc.Messages(ctx, 0, 0, mail.SpecialInbox)
	if len(messages) != 1 || messages[0].Message.UID != 2 ||
		messages[0].Message.Seen || !messages[0].Message.Flagged {
		t.Fatalf("after reconcile = %+v", messages)
	}
	folders, _ := svc.Folders(ctx, account.ID)
	if len(folders) != 1 || folders[0].Unread != 1 || folders[0].Total != 1 ||
		folders[0].SyncState != "ok" {
		t.Fatalf("folders = %+v", folders)
	}

	// Failure is reported, not papered over.
	syncer.err = errors.New("IMAP 登录失败")
	if err := svc.SyncAccount(ctx, account.ID); err == nil {
		t.Fatal("failing sync should error")
	}
	views, _ = svc.Accounts(ctx)
	if views[0].Status.State != SyncFailed || views[0].Status.Err == "" {
		t.Fatalf("failed status = %+v", views[0].Status)
	}
}
