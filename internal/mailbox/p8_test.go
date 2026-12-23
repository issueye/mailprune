package mailbox

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/secretbox"
	"github.com/learningdog1/mailprune/internal/store"
)

// TestOpsFIFOBackoffBlocksLater: a backed-off head op blocks the
// whole account queue — later ops never overtake it — and replay
// resumes in order once it is due.
func TestOpsFIFOBackoffBlocksLater(t *testing.T) {
	fx := newSendFixture(t)
	fx.imap.AddFolder("Projects")
	ctx := context.Background()
	fx.imap.Append("INBOX", opsRaw("Keep"))
	fx.imap.Append("INBOX", opsRaw("MoveMe"))
	msgs := syncAndList(t, fx)
	if err := fx.svc.MarkSeen(ctx, []int64{msgs["Keep"].ID}, true); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.MoveMessages(ctx, []int64{msgs["MoveMe"].ID}, "Projects"); err != nil {
		t.Fatal(err)
	}
	ops, _ := fx.svc.PendingOps(ctx, fx.account.ID)
	if len(ops) != 2 {
		t.Fatalf("ops = %+v, want 2", ops)
	}
	// Head op backs off for an hour (transient failure).
	if err := fx.svc.store.FinishOp(ops[0].ID, store.OpPending,
		"temporary", time.Now().Add(time.Hour).UnixMilli(), true, false); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	if len(fx.imap.FolderMsgs("Projects")) != 0 ||
		len(fx.imap.FolderMsgs("INBOX")) != 2 {
		t.Fatalf("later op overtook backed-off head: inbox=%d projects=%d",
			len(fx.imap.FolderMsgs("INBOX")), len(fx.imap.FolderMsgs("Projects")))
	}
	if pending, conflict := fx.svc.PendingOpCounts(); pending != 2 || conflict != 0 {
		t.Fatalf("pending=%d conflict=%d, want 2/0", pending, conflict)
	}
	// Head due again: both land, in order.
	if err := fx.svc.RetryPendingOp(ctx, ops[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	inbox := fx.imap.FolderMsgs("INBOX")
	if len(inbox) != 1 || !hasFlag(inbox[0].Flags, `\Seen`) ||
		len(fx.imap.FolderMsgs("Projects")) != 1 {
		t.Fatalf("after replay inbox=%+v projects=%d", inbox,
			len(fx.imap.FolderMsgs("Projects")))
	}
}

type stubOperator struct{ err error }

func (s stubOperator) ApplyOps(ctx context.Context, settings mail.Settings,
	secret string, ops []mail.RemoteOp) ([]mail.OpOutcome, error) {
	return nil, s.err
}

type stubSender struct {
	sendErr   error
	appendErr error
	deleteErr error
}

func (s stubSender) Send(ctx context.Context, settings mail.Settings, secret,
	from string, rcpts []string, raw []byte) error {
	return s.sendErr
}
func (s stubSender) Append(ctx context.Context, settings mail.Settings, secret,
	folder string, flags []string, raw []byte) (uint32, error) {
	return 0, s.appendErr
}
func (s stubSender) DeleteMessage(ctx context.Context, settings mail.Settings,
	secret, folder string, uid uint32) error {
	return s.deleteErr
}

// TestOfflineDoesNotBurnAttempts: connectivity failures back off
// without counting attempts, for both the op queue and the outbox,
// so a long offline stretch never parks work as conflict/failed.
func TestOfflineDoesNotBurnAttempts(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	fx.imap.Append("INBOX", opsRaw("Keep"))
	msgs := syncAndList(t, fx)
	if err := fx.svc.MarkSeen(ctx, []int64{msgs["Keep"].ID}, true); err != nil {
		t.Fatal(err)
	}
	fx.svc.Operator = stubOperator{err: fmt.Errorf("IMAP 连接失败（%w）: dial tcp: i/o timeout",
		provider.ErrConnection)}
	for i := 0; i < 12; i++ { // well past the old ~46min/8-attempt exhaustion
		_ = fx.svc.ProcessPendingOps(ctx, fx.account.ID)
		ops, _ := fx.svc.PendingOps(ctx, fx.account.ID)
		if len(ops) != 1 || ops[0].State != store.OpPending || ops[0].Attempts != 0 {
			t.Fatalf("round %d ops = %+v, want pending attempts=0", i, ops)
		}
		// Simulate the backoff elapsing.
		_ = fx.svc.store.FinishOp(ops[0].ID, store.OpPending, "", 0, false, false)
	}
	fx.svc.Operator = nil

	// Outbox: connection-stage send failures likewise.
	fx.svc.Sender = stubSender{sendErr: &provider.SendError{
		Stage: provider.StageConnect,
		Err:   fmt.Errorf("SMTP 连接失败（%w）: dial tcp: connection refused", provider.ErrConnection),
	}}
	item, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "offline", Body: "queued",
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		if err := fx.svc.ProcessOutbox(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := fx.svc.OutboxItem(ctx, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Attempts != 0 || got.NextRetryAt == 0 {
			t.Fatalf("round %d outbox = attempts %d next %d, want 0/backed-off",
				i, got.Attempts, got.NextRetryAt)
		}
		_ = fx.svc.store.FinishOutbox(item.ID, store.OutboxFailed, "", 1, false)
	}
}

// TestMoveRetryNoDuplicateCopy: COPY succeeds, expunge fails, the
// retry finishes the move without a second copy in the target.
func TestMoveRetryNoDuplicateCopy(t *testing.T) {
	fx := newSendFixture(t)
	fx.imap.SetNoMove(true)
	fx.imap.AddFolder("Projects")
	ctx := context.Background()
	fx.imap.Append("INBOX", opsRaw("MoveMe"))
	msgs := syncAndList(t, fx)
	if err := fx.svc.MoveMessages(ctx, []int64{msgs["MoveMe"].ID}, "Projects"); err != nil {
		t.Fatal(err)
	}
	fx.imap.SetFailExpunge(true)
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	if len(fx.imap.FolderMsgs("Projects")) != 1 ||
		len(fx.imap.FolderMsgs("INBOX")) != 1 {
		t.Fatalf("after failed expunge inbox=%d projects=%d, want 1/1",
			len(fx.imap.FolderMsgs("INBOX")), len(fx.imap.FolderMsgs("Projects")))
	}
	ops, _ := fx.svc.PendingOps(ctx, fx.account.ID)
	if len(ops) != 1 || !ops[0].CopyDone {
		t.Fatalf("ops = %+v, want copy_done recorded", ops)
	}
	fx.imap.SetFailExpunge(false)
	if err := fx.svc.RetryPendingOp(ctx, ops[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessPendingOps(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	if len(fx.imap.FolderMsgs("Projects")) != 1 ||
		len(fx.imap.FolderMsgs("INBOX")) != 0 {
		t.Fatalf("after retry inbox=%d projects=%d, want 0/1 (no duplicate)",
			len(fx.imap.FolderMsgs("INBOX")), len(fx.imap.FolderMsgs("Projects")))
	}
	if pending, conflict := fx.svc.PendingOpCounts(); pending+conflict != 0 {
		t.Fatalf("queue not drained: %d/%d", pending, conflict)
	}
}

// TestDraftEditedAfterQueueSurvivesSend: delivery deletes the draft
// only if it was not edited after queueing.
func TestDraftEditedAfterQueueSurvivesSend(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	draft, err := fx.svc.SaveDraft(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "v1", Body: "first version",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.QueueSend(ctx, DraftInput{
		ID: draft.ID, AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "v1", Body: "first version",
	}); err != nil {
		t.Fatal(err)
	}
	// New edits land while the send is queued.
	if _, err := fx.svc.SaveDraft(ctx, DraftInput{
		ID: draft.ID, AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "v2", Body: "edited after queueing",
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fx.smtp.Submissions()) != 1 {
		t.Fatalf("submissions = %d, want 1", len(fx.smtp.Submissions()))
	}
	kept, err := fx.svc.store.GetDraft(draft.ID)
	if err != nil || kept.Subject != "v2" {
		t.Fatalf("edited draft after send = %+v, %v; want kept v2", kept, err)
	}
}

// TestDraftDeleteOfflineTombstone: deleting a draft while the
// remote delete fails tombstones the server copy; the next dirty
// sweep removes it instead of leaving an orphan.
func TestDraftDeleteOfflineTombstone(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	draft, err := fx.svc.SaveDraft(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "bye", Body: "to delete",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fx.imap.FolderMsgs("Drafts")) != 1 {
		t.Fatal("draft not synced to server")
	}
	fx.svc.Sender = stubSender{deleteErr: errors.New("connection refused")}
	if err := fx.svc.DeleteDraft(ctx, draft.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.store.GetDraft(draft.ID); err == nil {
		t.Fatal("local draft still exists")
	}
	tombs, _ := fx.svc.DraftTombstones(ctx, fx.account.ID)
	if len(tombs) != 1 {
		t.Fatalf("tombstones = %+v, want 1", tombs)
	}
	fx.svc.Sender = nil
	fx.svc.SyncDirtyDrafts(ctx, fx.account.ID)
	tombs, _ = fx.svc.DraftTombstones(ctx, fx.account.ID)
	if len(tombs) != 0 || len(fx.imap.FolderMsgs("Drafts")) != 0 {
		t.Fatalf("after cleanup tombs=%v drafts=%d, want 0/0",
			tombs, len(fx.imap.FolderMsgs("Drafts")))
	}
}

// TestConcurrentDraftSyncNoDuplicates: racing dirty sweeps APPEND
// one server copy, not one per goroutine.
func TestConcurrentDraftSyncNoDuplicates(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	if _, err := fx.svc.store.SaveDraft(store.Draft{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "race", Body: "one copy only",
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fx.svc.SyncDirtyDrafts(ctx, fx.account.ID)
		}()
	}
	wg.Wait()
	if got := len(fx.imap.FolderMsgs("Drafts")); got != 1 {
		t.Fatalf("server draft copies = %d, want 1", got)
	}
}

// TestOpenRemoteDraft: another client's draft (with Bcc and an
// attachment) opens for editing linked to its server copy; saving
// replaces that copy instead of forking.
func TestOpenRemoteDraft(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	raw := "From: user@example.com\r\nTo: alice@example.com\r\n" +
		"Cc: carol@example.com\r\nBcc: hidden@example.com\r\n" +
		"Subject: remote draft\r\nDate: Mon, 22 Dec 2026 08:00:00 +0800\r\n" +
		"Message-Id: <remote-draft@example.com>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"b\"\r\n\r\n" +
		"--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\ndraft body here\r\n" +
		"--b\r\nContent-Type: application/pdf; name=\"a.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"a.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString([]byte("PDFDATA")) + "\r\n--b--\r\n"
	fx.imap.Append("Drafts", raw, `\Draft`)
	if err := fx.svc.SyncAccount(ctx, fx.account.ID); err != nil {
		t.Fatal(err)
	}
	waitBackfill(t, fx)
	msgs, err := fx.svc.Messages(ctx, 0, 0, mail.SpecialDrafts)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("draft messages = %+v, %v", msgs, err)
	}
	input, note, err := fx.svc.OpenRemoteDraft(ctx, msgs[0].ID)
	if err != nil || note != "" {
		t.Fatalf("OpenRemoteDraft = %+v, %q, %v", input, note, err)
	}
	if input.To != "alice@example.com" || input.Cc != "carol@example.com" ||
		input.Bcc != "hidden@example.com" || input.Subject != "remote draft" ||
		!strings.Contains(input.Body, "draft body here") ||
		len(input.Attachments) != 1 || input.Attachments[0].Filename != "a.pdf" {
		t.Fatalf("opened draft = %+v", input)
	}
	again, _, err := fx.svc.OpenRemoteDraft(ctx, msgs[0].ID)
	if err != nil || again.ID != input.ID {
		t.Fatalf("reopen forked draft: %d vs %d, %v", again.ID, input.ID, err)
	}
	input.Subject = "edited remote draft"
	input.Body = "edited body"
	if _, err := fx.svc.SaveDraft(ctx, input); err != nil {
		t.Fatal(err)
	}
	server := fx.imap.FolderMsgs("Drafts")
	if len(server) != 1 || !strings.Contains(server[0].Raw, "edited remote draft") {
		t.Fatalf("server drafts after edit = %d, want 1 edited copy", len(server))
	}
}

// TestReplyToAndCommaNames: replies prefer Reply-To; comma display
// names are quoted so address lists parse back as single addresses.
func TestReplyToAndCommaNames(t *testing.T) {
	fx := newSendFixture(t)
	raw := "From: \"Doe, John\" <john@example.com>\r\n" +
		"Reply-To: \"Roe, Jane\" <jane@example.com>\r\n" +
		"To: user@example.com, other@example.com\r\n" +
		"Cc: carol@example.com\r\nSubject: hello\r\n" +
		"Date: Mon, 22 Dec 2026 08:00:00 +0800\r\n" +
		"Message-Id: <hello@example.com>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nbody\r\n"
	fx.imap.Append("INBOX", raw)
	msgs := syncAndList(t, fx)
	msg := msgs["hello"]
	if msg.Message.ReplyToAddr != "jane@example.com" {
		t.Fatalf("reply-to not stored: %+v", msg.Message)
	}
	reply := fx.svc.ReplyInput(msg, true)
	parsed, err := ParseAddresses(reply.To)
	if err != nil || len(parsed) != 1 || parsed[0].Addr != "jane@example.com" ||
		parsed[0].Name != "Roe, Jane" {
		t.Fatalf("reply To = %q parsed %+v, %v", reply.To, parsed, err)
	}
	if strings.Contains(reply.Cc, "jane@example.com") ||
		strings.Contains(reply.Cc, "john@example.com") ||
		!strings.Contains(reply.Cc, "other@example.com") ||
		!strings.Contains(reply.Cc, "carol@example.com") {
		t.Fatalf("reply-all Cc = %q", reply.Cc)
	}
	// Address formatting/parsing round-trips and semicolon lists.
	addr := mail.Address{Name: "Doe, John", Addr: "john@example.com"}
	parsed, err = ParseAddresses(addr.String() + "; carol@example.com")
	if err != nil || len(parsed) != 2 || parsed[0].Name != "Doe, John" {
		t.Fatalf("roundtrip = %+v, %v", parsed, err)
	}
	parsed, err = ParseAddresses(`"Doe; John" <john@example.com>; carol@example.com`)
	if err != nil || len(parsed) != 2 || parsed[0].Name != "Doe; John" {
		t.Fatalf("semicolon name = %+v, %v", parsed, err)
	}
}

// slowSyncer records peak concurrency.
type slowSyncer struct {
	current atomic.Int32
	peak    atomic.Int32
	delay   time.Duration
}

func (s *slowSyncer) Sync(ctx context.Context, settings mail.Settings,
	secret string, cursors map[string]mail.FolderCursor) (mail.SyncResult, error) {
	n := s.current.Add(1)
	for {
		peak := s.peak.Load()
		if n <= peak || s.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	time.Sleep(s.delay)
	s.current.Add(-1)
	return mail.SyncResult{}, nil
}
func (s *slowSyncer) Watch(ctx context.Context, settings mail.Settings,
	secret string, notify func()) error {
	<-ctx.Done()
	return ctx.Err()
}

func p8Account(t *testing.T, st *store.Store, email string) store.Account {
	t.Helper()
	account, err := st.CreateAccount(mail.Settings{
		Email: email, ProviderKind: "manual",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthPassword,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	return account
}

// TestConcurrentSyncPerAccount: same-account syncs serialize,
// different accounts run in parallel, and every round notifies the
// UI state callback.
func TestConcurrentSyncPerAccount(t *testing.T) {
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	a := p8Account(t, st, "a@example.com")
	b := p8Account(t, st, "b@example.com")
	syncer := &slowSyncer{delay: 60 * time.Millisecond}
	svc := New(st, &fakeTester{}, syncer, logging.Discard())
	var changed atomic.Int32
	svc.OnStateChanged = func(accountID int64) { changed.Add(1) }
	ctx := context.Background()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = svc.SyncAccount(ctx, a.ID)
		}()
	}
	wg.Wait()
	if peak := syncer.peak.Load(); peak != 1 {
		t.Fatalf("same-account peak concurrency = %d, want 1", peak)
	}
	if changed.Load() != 4 {
		t.Fatalf("state-changed callbacks = %d, want 4", changed.Load())
	}

	syncer.peak.Store(0)
	wg.Add(2)
	go func() { defer wg.Done(); _ = svc.SyncAccount(ctx, a.ID) }()
	go func() { defer wg.Done(); _ = svc.SyncAccount(ctx, b.ID) }()
	wg.Wait()
	if peak := syncer.peak.Load(); peak != 2 {
		t.Fatalf("cross-account peak concurrency = %d, want 2", peak)
	}
}

// blockingOperator blocks one account's replay until released.
type blockingOperator struct {
	blockEmail string
	release    chan struct{}
	entered    chan struct{}
	once       sync.Once
}

func (o *blockingOperator) ApplyOps(ctx context.Context, settings mail.Settings,
	secret string, ops []mail.RemoteOp) ([]mail.OpOutcome, error) {
	if settings.Email == o.blockEmail {
		o.once.Do(func() { close(o.entered) })
		<-o.release
	}
	outcomes := make([]mail.OpOutcome, len(ops))
	for i := range outcomes {
		outcomes[i] = mail.OpOutcome{Status: mail.OpApplied}
	}
	return outcomes, nil
}

// TestOpsLockPerAccount: a slow account's replay does not block
// another account's.
func TestOpsLockPerAccount(t *testing.T) {
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	a := p8Account(t, st, "a@example.com")
	b := p8Account(t, st, "b@example.com")
	svc := New(st, &fakeTester{}, &fakeSyncer{}, logging.Discard())
	for _, account := range []store.Account{a, b} {
		if _, err := st.EnqueueOp(store.PendingOp{
			AccountID: account.ID, Kind: mail.OpMarkSeen,
			FolderName: "INBOX", UID: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	operator := &blockingOperator{blockEmail: a.Settings.Email,
		release: make(chan struct{}), entered: make(chan struct{})}
	svc.Operator = operator
	ctx := context.Background()
	doneA := make(chan error, 1)
	go func() { doneA <- svc.ProcessPendingOps(ctx, a.ID) }()
	<-operator.entered
	doneB := make(chan error, 1)
	go func() { doneB <- svc.ProcessPendingOps(ctx, b.ID) }()
	select {
	case err := <-doneB:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("account B replay blocked behind account A")
	}
	close(operator.release)
	if err := <-doneA; err != nil {
		t.Fatal(err)
	}
}

// TestNotifyJudgement: synced-empty first arrival notifies,
// UIDValidity rebuild and first sync do not.
func TestNotifyJudgement(t *testing.T) {
	account := store.Account{ID: 1}
	account.Settings.Email = "user@example.com"
	prefs := NotifyPrefs{Enabled: true, QuietHours: true, QuietStart: 22, QuietEnd: 8}
	noon := time.Date(2026, 12, 23, 12, 0, 0, 0, time.Local)
	result := func(validity uint32) mail.SyncResult {
		return mail.SyncResult{Folders: []mail.FolderSync{{
			Folder:      mail.Folder{Name: "INBOX", Special: mail.SpecialInbox},
			UIDValidity: validity,
			New: []mail.Message{{UID: 1, Subject: "hi",
				FromAddr: "alice@example.com"}},
		}}}
	}
	// Synced empty inbox, first arrival: notify.
	cursors := map[string]mail.FolderCursor{
		"INBOX": {UIDValidity: 7, MaxUID: 0, Synced: true}}
	if _, ok := newMailNotification(account, cursors, result(7), prefs, noon); !ok {
		t.Fatal("first arrival in synced-empty inbox did not notify")
	}
	// UIDValidity rebuild: no storm.
	if _, ok := newMailNotification(account, cursors, result(8), prefs, noon); ok {
		t.Fatal("validity rebuild notified")
	}
	// Never synced: history, no notify.
	cursors["INBOX"] = mail.FolderCursor{UIDValidity: 7}
	if _, ok := newMailNotification(account, cursors, result(7), prefs, noon); ok {
		t.Fatal("first sync notified")
	}
	// Quiet hours mark Quiet at night.
	cursors["INBOX"] = mail.FolderCursor{UIDValidity: 7, Synced: true}
	night := time.Date(2026, 12, 23, 23, 0, 0, 0, time.Local)
	if n, ok := newMailNotification(account, cursors, result(7), prefs, night); !ok || !n.Quiet {
		t.Fatalf("night notification = %+v, %v; want quiet", n, ok)
	}
}

// TestListSearchSummaryNoBody: list/search rows carry snippets, not
// bodies; the detail read carries the body.
func TestListSearchSummaryNoBody(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	fx.imap.Append("INBOX", opsRaw("SummaryMail"))
	msgs := syncAndList(t, fx)
	msg := msgs["SummaryMail"]
	if msg.Message.BodyText != "" || msg.Message.Snippet == "" ||
		!msg.Message.BodyFetched {
		t.Fatalf("list row = body %q snippet %q fetched %v",
			msg.Message.BodyText, msg.Message.Snippet, msg.Message.BodyFetched)
	}
	hits, err := fx.svc.Search(ctx, store.SearchQuery{Text: "SummaryMail"})
	if err != nil || len(hits) != 1 || hits[0].Message.BodyText != "" {
		t.Fatalf("search hits = %+v, %v", hits, err)
	}
	detail, err := fx.svc.Message(ctx, msg.ID)
	if err != nil || !strings.Contains(detail.Message.BodyText, "body of SummaryMail") {
		t.Fatalf("detail body = %q, %v", detail.Message.BodyText, err)
	}
}

// TestDecryptFailureSurfaced: a key mismatch is explicit in the
// account list and sync status, never a silent empty mask.
func TestDecryptFailureSurfaced(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mailprune.db")
	box1, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := store.Open(dbPath, box1)
	if err != nil {
		t.Fatal(err)
	}
	account := p8Account(t, st, "user@example.com")
	st.Close()

	key2 := make([]byte, secretbox.KeySize)
	key2[0] = 1
	box2, _ := secretbox.FromKey(key2)
	st2, err := store.Open(dbPath, box2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st2.Close)
	accounts, err := st2.ListAccounts()
	if err != nil || len(accounts) != 1 || !accounts[0].DecryptFailed ||
		accounts[0].SecretMask != "解密失败" {
		t.Fatalf("accounts = %+v, %v", accounts, err)
	}
	if _, err := st2.Secret(account.ID); !errors.Is(err, store.ErrDecrypt) {
		t.Fatalf("Secret err = %v, want ErrDecrypt", err)
	}
	svc := New(st2, &fakeTester{}, &fakeSyncer{}, logging.Discard())
	if err := svc.SyncAccount(context.Background(), account.ID); err == nil ||
		!strings.Contains(err.Error(), "解密失败") {
		t.Fatalf("SyncAccount err = %v, want decrypt guidance", err)
	}
	views, err := svc.Accounts(context.Background())
	if err != nil || len(views) != 1 ||
		!strings.Contains(views[0].Status.Err, "解密失败") {
		t.Fatalf("status = %+v, %v", views, err)
	}
}
