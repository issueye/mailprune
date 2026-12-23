package mailbox

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/fakemail"
	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/store"
)

// TestGBKMailReadableAndSearchable: GBK mail syncs, its body backfills
// as UTF-8, and full-text search finds the Chinese text.
func TestGBKMailReadableAndSearchable(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	fx.imap.Append("INBOX", fakemail.GBKMessage(
		"Alice <alice@example.com>", "发布计划确认", "本周五下午发版，请确认清单。"))
	if err := fx.svc.SyncAccount(ctx, fx.account.ID); err != nil {
		t.Fatalf("SyncAccount: %v", err)
	}
	msgs := syncAndListLocal(t, fx)
	msg, ok := msgs["发布计划确认"]
	if !ok {
		t.Fatalf("synced subjects = %v, want GBK subject decoded", msgs)
	}
	// List rows carry no body (summary columns); the detail read does.
	if msg.Message.BodyText != "" {
		t.Fatalf("list body = %q, want empty summary", msg.Message.BodyText)
	}
	detail, err := fx.svc.Message(ctx, msg.ID)
	if err != nil || !strings.Contains(detail.Message.BodyText, "本周五下午发版") {
		t.Fatalf("body = %q, %v; want readable Chinese", detail.Message.BodyText, err)
	}
	hits, err := fx.svc.Search(ctx, store.SearchQuery{Text: "下午发版"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("search hits = %+v, %v", hits, err)
	}
}

func attachmentMail(subject, body, filename, data string) string {
	return "From: Alice <alice@example.com>\r\nTo: user@example.com\r\n" +
		"Subject: " + subject + "\r\nDate: Mon, 22 Dec 2026 08:00:00 +0800\r\n" +
		"Message-Id: <" + subject + "@example.com>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"b\"\r\n\r\n" +
		"--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + body + "\r\n" +
		"--b\r\nContent-Type: application/pdf; name=\"" + filename + "\"\r\n" +
		"Content-Disposition: attachment; filename=\"" + filename + "\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString([]byte(data)) + "\r\n--b--\r\n"
}

// TestUIDValidityChangeClearsStale: a recreated folder's new message
// (same UID) must not inherit the old body/attachment/FTS, and the
// orphaned attachment file is removed.
func TestUIDValidityChangeClearsStale(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	fx.imap.Append("INBOX", attachmentMail("OldMail", "old unique body zzz", "old.pdf", "OLD-PDF"))
	msgs := syncAndList(t, fx)
	old := msgs["OldMail"]
	full, err := fx.svc.Message(ctx, old.ID)
	if err != nil || len(full.Attachments) != 1 {
		t.Fatalf("old attachments = %+v, %v", full.Attachments, err)
	}
	downloaded, err := fx.svc.DownloadAttachment(ctx, full.Attachments[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	absPath := filepath.Join(fx.svc.AttachmentsDir,
		filepath.FromSlash(downloaded.StoragePath))
	if _, err := os.Stat(absPath); err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}

	// Folder recreated: UID 1 is now a different message.
	fx.imap.ResetFolder("INBOX", 7777,
		opsRaw("NewMail"))
	if err := fx.svc.SyncAccount(ctx, fx.account.ID); err != nil {
		t.Fatalf("SyncAccount after reset: %v", err)
	}
	msgs = syncAndListLocal(t, fx)
	if len(msgs) != 1 {
		t.Fatalf("messages after reset = %v, want only NewMail", msgs)
	}
	fresh, ok := msgs["NewMail"]
	if !ok || fresh.Message.UID != 1 {
		t.Fatalf("fresh = %+v", msgs)
	}
	detail, err := fx.svc.Message(ctx, fresh.ID)
	if err != nil || strings.Contains(detail.Message.BodyText, "old unique") ||
		!strings.Contains(detail.Message.BodyText, "body of NewMail") {
		t.Fatalf("new body = %q, %v; want its own, not the old message's",
			detail.Message.BodyText, err)
	}
	if len(detail.Attachments) != 0 {
		t.Fatalf("new attachments = %+v, %v; want none inherited",
			detail.Attachments, err)
	}
	if hits, _ := fx.svc.Search(ctx, store.SearchQuery{Text: "old unique"}); len(hits) != 0 {
		t.Fatalf("stale body still searchable: %+v", hits)
	}
	if hits, _ := fx.svc.Search(ctx, store.SearchQuery{Text: "OldMail"}); len(hits) != 0 {
		t.Fatalf("stale subject still searchable: %+v", hits)
	}
	if _, err := os.Stat(absPath); !os.IsNotExist(err) {
		t.Fatalf("orphaned attachment file still present (stat err %v)", err)
	}
}

// TestServerFolderGonePrunesGhosts: a folder deleted on the server
// leaves the local list, unified counts and search; a renamed folder
// replaces its old name.
func TestServerFolderGonePrunesGhosts(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	fx.imap.AddFolder("Projects")
	fx.imap.Append("Projects", opsRaw("ProjectMail"))
	fx.imap.Append("Archive", opsRaw("ArchivedMail"))
	fx.imap.Append("INBOX", opsRaw("InboxMail"))
	if err := fx.svc.SyncAccount(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	folders, _ := fx.svc.Folders(ctx, fx.account.ID)
	names := map[string]bool{}
	for _, f := range folders {
		names[f.Folder.Name] = true
	}
	if !names["Projects"] || !names["Archive"] {
		t.Fatalf("folders before = %v", names)
	}

	fx.imap.RemoveFolder("Projects")
	fx.imap.RenameFolder("Archive", "ArchiveOld")
	if err := fx.svc.SyncAccount(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	folders, _ = fx.svc.Folders(ctx, fx.account.ID)
	names = map[string]bool{}
	for _, f := range folders {
		names[f.Folder.Name] = true
	}
	if names["Projects"] || names["Archive"] || !names["ArchiveOld"] {
		t.Fatalf("folders after delete/rename = %v, want no ghosts", names)
	}
	if hits, _ := fx.svc.Search(ctx, store.SearchQuery{Text: "ProjectMail"}); len(hits) != 0 {
		t.Fatalf("deleted folder mail still searchable: %+v", hits)
	}
	unified, _ := fx.svc.Folders(ctx, 0)
	for _, f := range unified {
		if f.Folder.Special == mail.SpecialArchive && f.Total != 0 {
			t.Fatalf("unified archive total = %d, want 0 (renamed away)", f.Total)
		}
		if f.Folder.Special == mail.SpecialInbox && f.Total != 1 {
			t.Fatalf("unified inbox total = %d, want 1", f.Total)
		}
	}
}

// TestDeleteAccountClearsFTSAndFiles: deleting an account removes its
// search entries and attachment files, except files another account
// still references.
func TestDeleteAccountClearsFTSAndFiles(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	fx.imap.Append("INBOX", attachmentMail("SharedFile", "account one unique qqq", "s.pdf", "SHARED"))
	msgs := syncAndList(t, fx)
	full, _ := fx.svc.Message(ctx, msgs["SharedFile"].ID)
	downloaded, err := fx.svc.DownloadAttachment(ctx, full.Attachments[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	absPath := filepath.Join(fx.svc.AttachmentsDir,
		filepath.FromSlash(downloaded.StoragePath))

	// Second account referencing the same content-addressed file.
	other, err := fx.svc.store.CreateAccount(mail.Settings{
		Email: "other@example.com", ProviderKind: "manual",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthPassword,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	folder, err := fx.svc.store.UpsertFolder(other.ID, mail.Folder{
		Name: "INBOX", Special: mail.SpecialInbox, Selectable: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.store.ApplyFolderSync(other.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: 2,
		Present: []mail.FlagState{{UID: 1}},
		New: []mail.Message{{UID: 1, Subject: "OtherMail", DateUnixMilli: 1000,
			BodyText: "account two body", BodyFetched: true, HasAttachments: true,
			Attachments: []mail.Attachment{{PartID: "2", Filename: "s.pdf",
				MimeType: "application/pdf", Encoding: "base64"}}}},
	}); err != nil {
		t.Fatal(err)
	}
	otherMsgs, _ := fx.svc.Messages(ctx, other.ID, folder.ID, mail.SpecialNone)
	otherFull, _ := fx.svc.Message(ctx, otherMsgs[0].ID)
	if err := fx.svc.store.MarkAttachmentDownloaded(
		otherFull.Attachments[0].ID, downloaded.SHA256, downloaded.StoragePath, 6); err != nil {
		t.Fatal(err)
	}

	if err := fx.svc.DeleteAccount(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	if hits, _ := fx.svc.Search(ctx, store.SearchQuery{Text: "account one unique"}); len(hits) != 0 {
		t.Fatalf("deleted account still searchable: %+v", hits)
	}
	if _, err := os.Stat(absPath); err != nil {
		t.Fatalf("shared file deleted with first account: %v", err)
	}
	if hits, _ := fx.svc.Search(ctx, store.SearchQuery{Text: "account two"}); len(hits) != 1 {
		t.Fatalf("other account search hits = %+v", hits)
	}
	if err := fx.svc.DeleteAccount(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(absPath); !os.IsNotExist(err) {
		t.Fatalf("file remains after last referencing account deleted (err %v)", err)
	}
	if hits, _ := fx.svc.Search(ctx, store.SearchQuery{Text: "account two"}); len(hits) != 0 {
		t.Fatalf("second deleted account still searchable: %+v", hits)
	}
}

// countingAppendSender counts Append calls and slows them down so
// concurrent processors overlap.
type countingAppendSender struct {
	provider.Sender
	appends atomic.Int32
}

func (c *countingAppendSender) Append(ctx context.Context, s mail.Settings,
	secret, folder string, flags []string, raw []byte) (uint32, error) {
	c.appends.Add(1)
	time.Sleep(150 * time.Millisecond)
	return c.Sender.Append(ctx, s, secret, folder, flags, raw)
}

// TestSentAppendClaimPreventsDuplicates: concurrent ProcessOutbox
// passes APPEND the Sent copy exactly once.
func TestSentAppendClaimPreventsDuplicates(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	flaky := &flakyAppendSender{Sender: fx.svc.syncer.(provider.Sender), failures: 1}
	fx.svc.Sender = flaky
	item, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "claim", Body: "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	sent, _ := fx.svc.OutboxItem(ctx, item.ID)
	if sent.State != store.OutboxSent || sent.SentAppended {
		t.Fatalf("sent-not-appended = %+v", sent)
	}
	if err := fx.svc.store.FinishOutbox(item.ID, store.OutboxSent,
		sent.LastError, time.Now().UnixMilli()-1, false); err != nil {
		t.Fatal(err)
	}
	counting := &countingAppendSender{Sender: fx.svc.syncer.(provider.Sender)}
	fx.svc.Sender = counting
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = fx.svc.ProcessOutbox(ctx)
		}()
	}
	wg.Wait()
	if got := counting.appends.Load(); got != 1 {
		t.Fatalf("APPEND calls = %d, want exactly 1", got)
	}
	if got := len(fx.imap.FolderMsgs("Sent")); got != 1 {
		t.Fatalf("Sent copies = %d, want 1", got)
	}
	done, _ := fx.svc.OutboxItem(ctx, item.ID)
	if !done.SentAppended || len(fx.smtp.Submissions()) != 1 {
		t.Fatalf("done = %+v, subs %d", done, len(fx.smtp.Submissions()))
	}
}

// TestSentItemNeverDowngradedToFailed: credential/sender failures on
// a sent-but-not-appended item keep it sent with an APPEND retry
// scheduled — never failed, never resent.
func TestSentItemNeverDowngradedToFailed(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	flaky := &flakyAppendSender{Sender: fx.svc.syncer.(provider.Sender), failures: 1}
	fx.svc.Sender = flaky
	item, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "keep sent", Body: "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	makeDue := func() {
		t.Helper()
		got, _ := fx.svc.OutboxItem(ctx, item.ID)
		if err := fx.svc.store.FinishOutbox(item.ID, store.OutboxSent,
			got.LastError, time.Now().UnixMilli()-1, false); err != nil {
			t.Fatal(err)
		}
	}

	// Credential failure: account switched to OAuth without a token.
	makeDue()
	settings := fx.account.Settings
	settings.AuthKind = mail.AuthOAuth2
	if _, err := fx.svc.store.UpdateAccount(fx.account.ID, settings, "", true); err != nil {
		t.Fatal(err)
	}
	fx.svc.Sender = nil
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := fx.svc.OutboxItem(ctx, item.ID)
	if got.State != store.OutboxSent || got.SentAppended ||
		got.NextRetryAt <= time.Now().UnixMilli() ||
		!strings.Contains(got.LastError, "已发送") {
		t.Fatalf("after credential failure = %+v, want sent + append retry", got)
	}
	settings.AuthKind = mail.AuthPassword
	// Flipping back to password needs the secret again: the OAuth
	// flip cleared it (no stale credentials either way).
	if _, err := fx.svc.store.UpdateAccount(fx.account.ID, settings, fx.imap.Pass, true); err != nil {
		t.Fatal(err)
	}

	// Sender unconfigured: a service whose syncer cannot send.
	makeDue()
	bare := New(fx.svc.store, &fakeTester{}, &fakeSyncer{}, logging.Discard())
	if err := bare.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = fx.svc.OutboxItem(ctx, item.ID)
	if got.State != store.OutboxSent || got.SentAppended {
		t.Fatalf("after sender failure = %+v, want still sent", got)
	}
	if len(fx.smtp.Submissions()) != 1 {
		t.Fatalf("submissions = %d, want exactly 1 (never resent)",
			len(fx.smtp.Submissions()))
	}

	// Recovery: the APPEND retry lands, still one submission.
	makeDue()
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = fx.svc.OutboxItem(ctx, item.ID)
	if !got.SentAppended || len(fx.smtp.Submissions()) != 1 ||
		len(fx.imap.FolderMsgs("Sent")) != 1 {
		t.Fatalf("recovered = %+v, subs %d, sent %d",
			got, len(fx.smtp.Submissions()), len(fx.imap.FolderMsgs("Sent")))
	}
}

// TestOutboxRawClearedAfterSend: raw_send clears on delivery,
// raw_sent (with Bcc) only after the Sent APPEND; neither lingers.
func TestOutboxRawClearedAfterSend(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	flaky := &flakyAppendSender{Sender: fx.svc.syncer.(provider.Sender), failures: 1}
	fx.svc.Sender = flaky
	item, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Bcc: "hidden@example.com", Subject: "raw", Body: "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := fx.svc.OutboxItem(ctx, item.ID)
	if got.State != store.OutboxSent || len(got.RawSend) != 0 {
		t.Fatalf("after delivery raw_send = %q, want cleared", got.RawSend)
	}
	if !strings.Contains(string(got.RawSent), "hidden@example.com") {
		t.Fatal("raw_sent should still carry Bcc until APPEND lands")
	}
	if err := fx.svc.store.FinishOutbox(item.ID, store.OutboxSent,
		got.LastError, time.Now().UnixMilli()-1, false); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = fx.svc.OutboxItem(ctx, item.ID)
	if !got.SentAppended || len(got.RawSend) != 0 || len(got.RawSent) != 0 {
		t.Fatalf("after append raw = %q/%q, want both cleared",
			got.RawSend, got.RawSent)
	}
	// The Sent copy on the server keeps the Bcc header.
	sent := fx.imap.FolderMsgs("Sent")
	if len(sent) != 1 || !strings.Contains(sent[0].Raw, "hidden@example.com") {
		t.Fatalf("sent copy = %+v", sent)
	}
}

// TestQueueSendDraftDoubleSubmit: queueing the same draft twice
// (double-click) yields one outbox item and one delivery.
func TestQueueSendDraftDoubleSubmit(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	draft, err := fx.svc.SaveDraft(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "double", Body: "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	input := DraftInput{ID: draft.ID, AccountID: fx.account.ID,
		To: "alice@example.com", Subject: "double", Body: "body"}
	var items [2]store.OutboxItem
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var err error
			items[i], err = fx.svc.QueueSend(ctx, input)
			if err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if items[0].ID != items[1].ID {
		t.Fatalf("double submit queued two items: %d and %d",
			items[0].ID, items[1].ID)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fx.smtp.Submissions()) != 1 {
		t.Fatalf("submissions = %d, want 1", len(fx.smtp.Submissions()))
	}
	if drafts, _ := fx.svc.Drafts(ctx, fx.account.ID); len(drafts) != 0 {
		t.Fatalf("draft residual after send: %+v", drafts)
	}
}

// TestPurgeWithoutUIDPlusConflictsVisibly: deleting inside Trash on a
// server without UIDPLUS parks a conflict and deletes nothing.
func TestPurgeWithoutUIDPlusConflictsVisibly(t *testing.T) {
	fx := newSendFixture(t)
	fx.imap.SetNoUIDPlus(true)
	ctx := context.Background()
	fx.imap.Append("Trash", opsRaw("PurgeMe"))
	fx.imap.Append("Trash", opsRaw("OtherDeleted"), `\Deleted`)
	if err := fx.svc.SyncAccount(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	trash, _ := fx.svc.Messages(ctx, 0, 0, mail.SpecialTrash)
	var target store.Message
	for _, m := range trash {
		if m.Message.Subject == "PurgeMe" {
			target = m
		}
	}
	if target.ID == 0 {
		t.Fatalf("trash messages = %+v", trash)
	}
	if err := fx.svc.DeleteMessages(ctx, []int64{target.ID}); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	ops, _ := fx.svc.PendingOps(ctx, fx.account.ID)
	if len(ops) != 1 || ops[0].State != store.OpConflict ||
		!strings.Contains(ops[0].LastError, "UIDPLUS") {
		t.Fatalf("purge op = %+v, want UIDPLUS conflict", ops)
	}
	if got := fx.imap.FolderMsgs("Trash"); len(got) != 2 {
		t.Fatalf("server trash = %d messages, want both kept", len(got))
	}
}

// TestMoveCopyFailureStaysPending: a COPY failure during replay keeps
// the source on the server and the op pending for retry.
func TestMoveCopyFailureStaysPending(t *testing.T) {
	fx := newSendFixture(t)
	fx.imap.SetNoMove(true)
	fx.imap.SetFailCopy(true)
	ctx := context.Background()
	fx.imap.Append("INBOX", opsRaw("MoveMe"))
	msgs := syncAndList(t, fx)
	if err := fx.svc.MoveMessages(ctx, []int64{msgs["MoveMe"].ID}, "Archive"); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	ops, _ := fx.svc.PendingOps(ctx, fx.account.ID)
	if len(ops) != 1 || ops[0].State != store.OpPending || ops[0].LastError == "" {
		t.Fatalf("move op = %+v, want pending with error", ops)
	}
	inbox := fx.imap.FolderMsgs("INBOX")
	if len(inbox) != 1 || hasFlag(inbox[0].Flags, `\Deleted`) ||
		len(fx.imap.FolderMsgs("Archive")) != 0 {
		t.Fatalf("source after failed COPY = %+v, archive %d",
			inbox, len(fx.imap.FolderMsgs("Archive")))
	}
	fx.imap.SetFailCopy(false)
	if err := fx.svc.RetryPendingOp(ctx, ops[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	if len(fx.imap.FolderMsgs("INBOX")) != 0 ||
		len(fx.imap.FolderMsgs("Archive")) != 1 {
		t.Fatalf("after retry inbox=%d archive=%d, want 0/1",
			len(fx.imap.FolderMsgs("INBOX")), len(fx.imap.FolderMsgs("Archive")))
	}
}
