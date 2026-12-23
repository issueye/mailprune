package mailbox

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/store"
)

func opsRaw(subject string) string {
	return "From: Alice <alice@example.com>\r\nTo: user@example.com\r\nSubject: " +
		subject + "\r\nDate: Mon, 22 Dec 2026 08:00:00 +0800\r\n" +
		"Message-Id: <" + subject + "@example.com>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nbody of " + subject + "\r\n"
}

// waitBackfill blocks until the background body backfill for the
// fixture account finishes (it no longer runs inside SyncAccount).
func waitBackfill(t *testing.T, fx *sendFixture) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		fx.svc.mu.Lock()
		running := fx.svc.backfillRunning[fx.account.ID]
		fx.svc.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("body backfill did not finish")
}

// syncAndList syncs the fixture account and returns inbox messages by subject.
func syncAndList(t *testing.T, fx *sendFixture) map[string]store.Message {
	t.Helper()
	ctx := context.Background()
	if err := fx.svc.SyncAccount(ctx, fx.account.ID); err != nil {
		t.Fatalf("SyncAccount: %v", err)
	}
	waitBackfill(t, fx)
	msgs, err := fx.svc.Messages(ctx, 0, 0, mail.SpecialInbox)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.Message{}
	for _, m := range msgs {
		out[m.Message.Subject] = m
	}
	return out
}

func hasFlag(flags []string, want string) bool {
	for _, f := range flags {
		if f == want {
			return true
		}
	}
	return false
}

// TestOfflineOpsReplayConsistent: ops apply locally at once while the
// server is untouched, then replay makes the server match.
func TestOfflineOpsReplayConsistent(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	fx.imap.Append("INBOX", opsRaw("Keep"))
	fx.imap.Append("INBOX", opsRaw("TrashMe"))
	fx.imap.Append("INBOX", opsRaw("ArchiveMe"))
	msgs := syncAndList(t, fx)
	if len(msgs) != 3 {
		t.Fatalf("synced %d messages, want 3", len(msgs))
	}

	// Offline operations: seen+star one, delete one, archive one.
	if err := fx.svc.MarkSeen(ctx, []int64{msgs["Keep"].ID}, true); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.SetFlagged(ctx, []int64{msgs["Keep"].ID}, true); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.DeleteMessages(ctx, []int64{msgs["TrashMe"].ID}); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ArchiveMessages(ctx, []int64{msgs["ArchiveMe"].ID}); err != nil {
		t.Fatal(err)
	}

	// Local state already reflects every op.
	local := syncAndListLocal(t, fx)
	if len(local) != 1 || !local["Keep"].Message.Seen || !local["Keep"].Message.Flagged {
		t.Fatalf("optimistic local state wrong: %+v", local)
	}
	pending, conflict := fx.svc.PendingOpCounts()
	if pending != 4 || conflict != 0 {
		t.Fatalf("pending=%d conflict=%d, want 4/0", pending, conflict)
	}
	// Server untouched until replay.
	if got := fx.imap.FolderMsgs("INBOX"); len(got) != 3 ||
		hasFlag(got[0].Flags, `\Seen`) {
		t.Fatalf("server changed before replay: %+v", got)
	}
	if len(fx.imap.FolderMsgs("Trash")) != 0 {
		t.Fatal("trash filled before replay")
	}

	// Replay: server converges, queue drains.
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatalf("ProcessPendingOps: %v", err)
	}
	pending, conflict = fx.svc.PendingOpCounts()
	if pending != 0 || conflict != 0 {
		t.Fatalf("after replay pending=%d conflict=%d", pending, conflict)
	}
	inbox := fx.imap.FolderMsgs("INBOX")
	if len(inbox) != 1 || !hasFlag(inbox[0].Flags, `\Seen`) ||
		!hasFlag(inbox[0].Flags, `\Flagged`) {
		t.Fatalf("server inbox after replay: %+v", inbox)
	}
	if len(fx.imap.FolderMsgs("Trash")) != 1 ||
		len(fx.imap.FolderMsgs("Archive")) != 1 {
		t.Fatalf("trash=%d archive=%d, want 1/1",
			len(fx.imap.FolderMsgs("Trash")), len(fx.imap.FolderMsgs("Archive")))
	}

	// A following sync shows the moved mail in its new folders.
	if err := fx.svc.SyncAccount(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	trash, _ := fx.svc.Messages(ctx, 0, 0, mail.SpecialTrash)
	archive, _ := fx.svc.Messages(ctx, 0, 0, mail.SpecialArchive)
	if len(trash) != 1 || trash[0].Message.Subject != "TrashMe" ||
		len(archive) != 1 || archive[0].Message.Subject != "ArchiveMe" {
		t.Fatalf("post-sync trash=%+v archive=%+v", trash, archive)
	}
}

func syncAndListLocal(t *testing.T, fx *sendFixture) map[string]store.Message {
	t.Helper()
	waitBackfill(t, fx)
	msgs, err := fx.svc.Messages(context.Background(), 0, 0, mail.SpecialInbox)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.Message{}
	for _, m := range msgs {
		out[m.Message.Subject] = m
	}
	return out
}

// TestMoveCopyFallback: without the MOVE capability the replay still
// lands the message via COPY + STORE \Deleted + EXPUNGE.
func TestMoveCopyFallback(t *testing.T) {
	fx := newSendFixture(t)
	fx.imap.SetNoMove(true)
	fx.imap.AddFolder("Projects")
	ctx := context.Background()
	fx.imap.Append("INBOX", opsRaw("MoveMe"))
	msgs := syncAndList(t, fx)
	if err := fx.svc.MoveMessages(ctx, []int64{msgs["MoveMe"].ID}, "Projects"); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	if len(fx.imap.FolderMsgs("INBOX")) != 0 ||
		len(fx.imap.FolderMsgs("Projects")) != 1 {
		t.Fatalf("inbox=%d projects=%d, want 0/1",
			len(fx.imap.FolderMsgs("INBOX")), len(fx.imap.FolderMsgs("Projects")))
	}
	if pending, conflict := fx.svc.PendingOpCounts(); pending+conflict != 0 {
		t.Fatalf("queue not drained: %d/%d", pending, conflict)
	}
}

// TestOpConflictsAreVisible: vanished message, missing target folder
// and UIDValidity change each park as a conflict with a reason;
// dismiss and retry-after-fix both work.
func TestOpConflictsAreVisible(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	uidGone := fx.imap.Append("INBOX", opsRaw("Gone"))
	fx.imap.Append("INBOX", opsRaw("NoTarget"))
	fx.imap.Append("INBOX", opsRaw("Recreated"))
	msgs := syncAndList(t, fx)

	// 1) Message expunged by another client before replay.
	fx.imap.Expunge("INBOX", uidGone)
	if err := fx.svc.DeleteMessages(ctx, []int64{msgs["Gone"].ID}); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	ops, _ := fx.svc.PendingOps(ctx, fx.account.ID)
	if len(ops) != 1 || ops[0].State != store.OpConflict ||
		!strings.Contains(ops[0].LastError, "已不在") {
		t.Fatalf("gone conflict = %+v", ops)
	}
	// Dismiss hands truth back to the server.
	if err := fx.svc.DismissPendingOp(ctx, ops[0].ID); err != nil {
		t.Fatal(err)
	}

	// 2) Target folder deleted before replay; retry after recreating.
	fx.imap.AddFolder("Projects")
	if err := fx.svc.MoveMessages(ctx, []int64{msgs["NoTarget"].ID}, "Projects"); err != nil {
		t.Fatal(err)
	}
	fx.imap.RemoveFolder("Projects")
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	ops, _ = fx.svc.PendingOps(ctx, fx.account.ID)
	if len(ops) != 1 || ops[0].State != store.OpConflict ||
		!strings.Contains(ops[0].LastError, "目标文件夹") {
		t.Fatalf("target conflict = %+v", ops)
	}
	fx.imap.AddFolder("Projects")
	if err := fx.svc.RetryPendingOp(ctx, ops[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	if len(fx.imap.FolderMsgs("Projects")) != 1 {
		t.Fatal("retry after recreating target did not move")
	}

	// 3) Folder recreated (UIDValidity changed) before replay.
	if err := fx.svc.MarkSeen(ctx, []int64{msgs["Recreated"].ID}, true); err != nil {
		t.Fatal(err)
	}
	fx.imap.SetUIDValidity("INBOX", 9999)
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	ops, _ = fx.svc.PendingOps(ctx, fx.account.ID)
	if len(ops) != 1 || ops[0].State != store.OpConflict ||
		!strings.Contains(ops[0].LastError, "UIDValidity") {
		t.Fatalf("validity conflict = %+v", ops)
	}
}

// TestSyncDoesNotRollbackPending: reconciliation keeps local
// optimistic state while ops are unreplayed — flags are not
// overwritten and a pending-deleted message is not resurrected.
func TestSyncDoesNotRollbackPending(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	fx.imap.Append("INBOX", opsRaw("SeenMail"), `\Seen`)
	fx.imap.Append("INBOX", opsRaw("DeleteMe"))
	msgs := syncAndList(t, fx)
	if !msgs["SeenMail"].Message.Seen {
		t.Fatal("seed should be seen")
	}
	// Local last write: mark unseen (twice toggled — coalesced to one op).
	if err := fx.svc.MarkSeen(ctx, []int64{msgs["SeenMail"].ID}, true); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.MarkSeen(ctx, []int64{msgs["SeenMail"].ID}, false); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.DeleteMessages(ctx, []int64{msgs["DeleteMe"].ID}); err != nil {
		t.Fatal(err)
	}
	if pending, _ := fx.svc.PendingOpCounts(); pending != 2 {
		t.Fatalf("pending = %d, want 2 (flag coalesced)", pending)
	}

	// Reconcile with server truth that disagrees: SeenMail still seen
	// there, DeleteMe still present there.
	folder, err := fx.svc.store.FolderBySpecial(fx.account.ID, mail.SpecialInbox)
	if err != nil {
		t.Fatal(err)
	}
	seenUID := msgs["SeenMail"].Message.UID
	deleteUID := msgs["DeleteMe"].Message.UID
	err = fx.svc.store.ApplyFolderSync(fx.account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1001, UIDNext: 10,
		Present: []mail.FlagState{
			{UID: seenUID, Seen: true}, {UID: deleteUID, Seen: false}},
		New: []mail.Message{
			{UID: seenUID, Subject: "SeenMail", Seen: true},
			{UID: deleteUID, Subject: "DeleteMe", Seen: false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	local := syncAndListLocal(t, fx)
	if len(local) != 1 {
		t.Fatalf("pending delete resurrected: %+v", local)
	}
	if local["SeenMail"].Message.Seen {
		t.Fatal("pending mark-unseen rolled back by sync")
	}
}
