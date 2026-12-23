package store

import (
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/secretbox"
)

func p8Store(t *testing.T) (*Store, Account) {
	t.Helper()
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	account, err := st.CreateAccount(mail.Settings{
		Email: "user@example.com", IMAPHost: "imap.example.com", IMAPPort: 993,
		IMAPSecurity: mail.SecurityTLS, SMTPHost: "smtp.example.com",
		SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthPassword,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	return st, account
}

// TestDuePendingOpsFIFOPrefix: due ops are a strict prefix; a
// backed-off head blocks later ops, a conflict does not.
func TestDuePendingOpsFIFOPrefix(t *testing.T) {
	st, account := p8Store(t)
	enqueue := func(uid uint32) PendingOp {
		op, err := st.EnqueueOp(PendingOp{
			AccountID: account.ID, Kind: mail.OpMarkSeen,
			FolderName: "INBOX", UID: uid,
			MessageID: "<m@example.com>",
		})
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	first, second, third := enqueue(1), enqueue(2), enqueue(3)
	if first.MessageID != "<m@example.com>" {
		t.Fatalf("message id not stored: %+v", first)
	}
	now := time.Now().UnixMilli()
	if err := st.FinishOp(second.ID, OpPending, "backoff",
		now+3600_000, false, false); err != nil {
		t.Fatal(err)
	}
	due, err := st.DuePendingOps(account.ID, now)
	if err != nil || len(due) != 1 || due[0].ID != first.ID {
		t.Fatalf("due = %+v, %v; want only head before backoff", due, err)
	}
	// Conflict head does not block the queue.
	if err := st.FinishOp(first.ID, OpConflict, "gone", 0, true, false); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishOp(second.ID, OpPending, "", 0, false, true); err != nil {
		t.Fatal(err)
	}
	due, err = st.DuePendingOps(account.ID, now)
	if err != nil || len(due) != 2 || due[0].ID != second.ID || due[1].ID != third.ID {
		t.Fatalf("due after conflict = %+v, %v", due, err)
	}
	if !due[0].CopyDone {
		t.Fatal("copy_done not persisted")
	}
	// Attempts: counted vs connectivity (uncounted).
	if err := st.FinishOp(second.ID, OpPending, "offline", 0, false, false); err != nil {
		t.Fatal(err)
	}
	op, _ := st.GetPendingOp(second.ID)
	if op.Attempts != 0 {
		t.Fatalf("attempts = %d after uncounted failure, want 0", op.Attempts)
	}
	if err := st.FinishOp(second.ID, OpPending, "refused", 0, true, false); err != nil {
		t.Fatal(err)
	}
	op, _ = st.GetPendingOp(second.ID)
	if op.Attempts != 1 || !op.CopyDone {
		t.Fatalf("op = %+v, want attempts=1 copy_done sticky", op)
	}
}

// TestSplitSQLStatements: semicolons inside literals/comments do
// not split a migration statement.
func TestSplitSQLStatements(t *testing.T) {
	script := "CREATE TABLE t (a TEXT DEFAULT 'x;y');\n" +
		"-- comment; with semicolon\n" +
		"INSERT INTO t VALUES ('it''s;ok');\n" +
		"UPDATE t SET a='z'"
	stmts := splitSQLStatements(script)
	if len(stmts) != 3 {
		t.Fatalf("stmts = %q, want 3", stmts)
	}
	if !strings.Contains(stmts[0], "'x;y'") ||
		!strings.Contains(stmts[1], "'it''s;ok'") {
		t.Fatalf("stmts = %q", stmts)
	}
}

// TestDraftTombstoneAndUnchangedDelete covers the P8 draft tables.
func TestDraftTombstoneAndUnchangedDelete(t *testing.T) {
	st, account := p8Store(t)
	draft, err := st.SaveDraft(Draft{AccountID: account.ID, Subject: "d"})
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := st.DeleteDraftIfUnchanged(draft.ID, draft.UpdatedAt+1)
	if err != nil || deleted {
		t.Fatalf("deleted=%v err=%v, want kept (edited since)", deleted, err)
	}
	deleted, err = st.DeleteDraftIfUnchanged(draft.ID, draft.UpdatedAt)
	if err != nil || !deleted {
		t.Fatalf("deleted=%v err=%v, want deleted", deleted, err)
	}
	if err := st.AddDraftTombstone(account.ID, "Drafts", 9); err != nil {
		t.Fatal(err)
	}
	if err := st.AddDraftTombstone(account.ID, "Drafts", 9); err != nil {
		t.Fatal(err) // idempotent
	}
	tombs, err := st.DraftTombstones(account.ID)
	if err != nil || len(tombs) != 1 || tombs[0].UID != 9 {
		t.Fatalf("tombs = %+v, %v", tombs, err)
	}
	if err := st.ClearDraftTombstone(account.ID, "Drafts", 9); err != nil {
		t.Fatal(err)
	}
	tombs, _ = st.DraftTombstones(0)
	if len(tombs) != 0 {
		t.Fatalf("tombs after clear = %+v", tombs)
	}
	// Remote-linked draft round-trips and is found by remote copy.
	linked, err := st.InsertDraftLink(Draft{
		AccountID: account.ID, Subject: "remote",
		RemoteFolder: "Drafts", RemoteUID: 42,
		MessageID: "<remote@example.com>",
	})
	if err != nil || linked.Dirty {
		t.Fatalf("linked = %+v, %v; want clean", linked, err)
	}
	found, err := st.DraftByRemote(account.ID, "Drafts", 42)
	if err != nil || found.ID != linked.ID || found.MessageID != "<remote@example.com>" {
		t.Fatalf("found = %+v, %v", found, err)
	}
}

// TestBackfillAttachmentsClearsLegacyJSON: the legacy backfill runs
// once; reopening does not rescan/reinsert.
func TestBackfillAttachmentsClearsLegacyJSON(t *testing.T) {
	st, account := p8Store(t)
	folder, err := st.UpsertFolder(account.ID, mail.Folder{
		Name: "INBOX", Special: mail.SpecialInbox, Selectable: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1,
		Present: []mail.FlagState{{UID: 1}},
		New:     []mail.Message{{UID: 1, Subject: "legacy"}},
	}); err != nil {
		t.Fatal(err)
	}
	msgs, _ := st.ListMessages(account.ID, folder.ID, "", 10)
	if len(msgs) != 1 {
		t.Fatalf("msgs = %+v", msgs)
	}
	legacy := `[{"PartID":"","Filename":"old.pdf","MimeType":"application/pdf","Size":3}]`
	if _, err := st.db.Exec(`UPDATE messages SET attachments_json=? WHERE id=?`,
		legacy, msgs[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := st.backfillAttachments(); err != nil {
		t.Fatal(err)
	}
	var jsonLeft string
	_ = st.db.QueryRow(`SELECT attachments_json FROM messages WHERE id=?`,
		msgs[0].ID).Scan(&jsonLeft)
	if jsonLeft != "[]" {
		t.Fatalf("attachments_json = %q, want cleared", jsonLeft)
	}
	atts, _ := st.Attachments(msgs[0].ID)
	if len(atts) != 1 {
		t.Fatalf("attachments = %+v, want 1", atts)
	}
	if err := st.backfillAttachments(); err != nil {
		t.Fatal(err)
	}
	atts, _ = st.Attachments(msgs[0].ID)
	if len(atts) != 1 {
		t.Fatalf("attachments after second backfill = %+v, want still 1", atts)
	}
}
