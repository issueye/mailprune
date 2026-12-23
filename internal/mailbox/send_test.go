package mailbox

import (
	"context"
	"encoding/base64"
	"errors"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/fakemail"
	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/secretbox"
	"github.com/learningdog1/mailprune/internal/store"
)

type sendFixture struct {
	svc     *Service
	account store.Account
	imap    *fakemail.IMAP
	smtp    *fakemail.SMTP
}

func newSendFixture(t *testing.T) *sendFixture {
	t.Helper()
	imapFake, clientTLS := fakemail.NewIMAP(t, false)
	smtpFake, _ := fakemail.NewSMTP(t, false, "PLAIN LOGIN")
	generic := &provider.Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	box, err := secretbox.FromKey(make([]byte, secretbox.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	svc := New(st, generic, generic, logging.Discard())
	svc.AttachmentsDir = t.TempDir()
	ihost, iport := imapFake.HostPort()
	shost, sport := smtpFake.HostPort()
	account, err := st.CreateAccount(mail.Settings{
		Email: imapFake.User, DisplayName: "我",
		IMAPHost: ihost, IMAPPort: iport, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: shost, SMTPPort: sport, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthPassword,
	}, imapFake.Pass)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []mail.Folder{
		{Name: "INBOX", Special: mail.SpecialInbox, Selectable: true},
		{Name: "Sent", Special: mail.SpecialSent, Selectable: true},
		{Name: "Drafts", Special: mail.SpecialDrafts, Selectable: true},
	} {
		if _, err := st.UpsertFolder(account.ID, f); err != nil {
			t.Fatal(err)
		}
	}
	return &sendFixture{svc: svc, account: account, imap: imapFake, smtp: smtpFake}
}

func decodeHeader(t *testing.T, raw, key string) string {
	t.Helper()
	for _, line := range strings.Split(raw, "\r\n") {
		if strings.HasPrefix(line, key+":") {
			value := strings.TrimSpace(strings.TrimPrefix(line, key+":"))
			dec := &mime.WordDecoder{}
			if out, err := dec.DecodeHeader(value); err == nil {
				return out
			}
			return value
		}
	}
	return ""
}

// TestQueueSendWithAttachmentAndBcc: SMTP copy hides Bcc, Sent copy
// keeps it, Chinese subject/filename encode, attachment bytes ride
// base64, and the outbox ends sent+appended (invisible in the list).
func TestQueueSendWithAttachmentAndBcc(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	attachPath := filepath.Join(t.TempDir(), "报告.pdf")
	if err := os.WriteFile(attachPath, []byte("PDF-BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}
	att, err := fx.svc.AddComposeAttachment(attachPath)
	if err != nil {
		t.Fatal(err)
	}
	item, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID:   fx.account.ID,
		To:          "Alice <alice@example.com>",
		Bcc:         "hidden@example.com",
		Subject:     "中文主题测试",
		Body:        "你好，这是正文。",
		Attachments: []store.DraftAttachment{att},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	subs := fx.smtp.Submissions()
	if len(subs) != 1 || len(subs[0].Rcpts) != 2 {
		t.Fatalf("submissions = %+v", subs)
	}
	raw := subs[0].Raw
	if strings.Contains(raw, "Bcc:") || strings.Contains(raw, "hidden@example.com") {
		t.Fatalf("SMTP copy leaks Bcc:\n%s", raw)
	}
	if got := decodeHeader(t, raw, "Subject"); got != "中文主题测试" {
		t.Fatalf("subject decoded = %q\n%s", got, raw)
	}
	if !strings.Contains(raw, base64.StdEncoding.EncodeToString([]byte("PDF-BYTES"))) {
		t.Fatalf("attachment base64 missing:\n%s", raw)
	}
	if !strings.Contains(raw, "filename") ||
		(!strings.Contains(raw, "filename*=utf-8") && !strings.Contains(raw, "=?utf-8")) {
		t.Fatalf("chinese filename not encoded:\n%s", raw)
	}
	sent := fx.imap.FolderMsgs("Sent")
	if len(sent) != 1 || !strings.Contains(sent[0].Raw, "hidden@example.com") {
		t.Fatalf("sent copy = %+v", sent)
	}
	done, err := fx.svc.OutboxItem(ctx, item.ID)
	if err != nil || done.State != store.OutboxSent || !done.SentAppended {
		t.Fatalf("outbox done = %+v, %v", done, err)
	}
	if pending, _ := fx.svc.Outbox(ctx, 0); len(pending) != 0 {
		t.Fatalf("pending after send = %+v", pending)
	}
}

// TestReplyThreadingHeaders: reply-all excludes self, carries
// In-Reply-To and the extended References chain on the wire.
func TestReplyThreadingHeaders(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	msg := store.Message{
		AccountID: fx.account.ID,
		Message: mail.Message{
			MessageID: "<parent@example.com>", References: "<root@example.com>",
			Subject: "发布计划", FromName: "Alice", FromAddr: "alice@example.com",
			ToAddrs:       "user@example.com, bob@example.com",
			CcAddrs:       "carol@example.com",
			DateUnixMilli: time.Now().UnixMilli(), BodyText: "原正文",
		},
	}
	input := fx.svc.ReplyInput(msg, true)
	if input.AccountID != fx.account.ID || input.Subject != "Re: 发布计划" ||
		!strings.Contains(input.Cc, "bob@example.com") ||
		!strings.Contains(input.Cc, "carol@example.com") ||
		strings.Contains(input.Cc, "user@example.com") ||
		!strings.Contains(input.Body, "> 原正文") {
		t.Fatalf("reply input = %+v", input)
	}
	if _, err := fx.svc.QueueSend(ctx, input); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	subs := fx.smtp.Submissions()
	if len(subs) != 1 {
		t.Fatalf("submissions = %+v", subs)
	}
	raw := subs[0].Raw
	if !strings.Contains(raw, "In-Reply-To: <parent@example.com>") {
		t.Fatalf("missing In-Reply-To:\n%s", raw)
	}
	refs := decodeHeader(t, raw, "References")
	if !strings.Contains(refs, "<root@example.com>") ||
		!strings.Contains(refs, "<parent@example.com>") {
		t.Fatalf("References = %q\n%s", refs, raw)
	}
}

// TestDraftSyncAppendAndReplace: saving a draft APPENDs it to Drafts;
// editing APPENDs the new copy and expunges the old one.
func TestDraftSyncAppendAndReplace(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	draft, err := fx.svc.SaveDraft(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "草稿一", Body: "第一版",
	})
	if err != nil {
		t.Fatal(err)
	}
	if draft.Dirty || draft.RemoteUID == 0 {
		t.Fatalf("draft after save = %+v, want synced", draft)
	}
	msgs := fx.imap.FolderMsgs("Drafts")
	if len(msgs) != 1 || decodeHeader(t, msgs[0].Raw, "Subject") != "草稿一" {
		t.Fatalf("drafts folder = %+v", msgs)
	}
	draft, err = fx.svc.SaveDraft(ctx, DraftInput{
		ID: draft.ID, AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "草稿一", Body: "第二版",
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs = fx.imap.FolderMsgs("Drafts")
	if len(msgs) != 1 || msgs[0].UID != draft.RemoteUID ||
		strings.Contains(msgs[0].Raw, "=E7=AC=AC=E4=B8=80=E7=89=88") {
		t.Fatalf("drafts after edit = %+v (remote uid %d)", msgs, draft.RemoteUID)
	}
}

// TestSendFailureBackoffAndManualRetry: a pre-DATA failure lands in
// failed with a backoff, is not resent before it is due, and manual
// retry delivers once the server accepts again.
func TestSendFailureBackoffAndManualRetry(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	fx.smtp.SetRejectRcpt(true)
	item, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "会失败", Body: "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	failed, _ := fx.svc.OutboxItem(ctx, item.ID)
	if failed.State != store.OutboxFailed || failed.Attempts != 1 ||
		failed.NextRetryAt <= time.Now().UnixMilli() || failed.LastError == "" {
		t.Fatalf("failed item = %+v", failed)
	}
	// Not due yet: another pass must not resend.
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	again, _ := fx.svc.OutboxItem(ctx, item.ID)
	if again.Attempts != 1 || len(fx.smtp.Submissions()) != 0 {
		t.Fatalf("resent before backoff due: %+v", again)
	}
	fx.smtp.SetRejectRcpt(false)
	if err := fx.svc.RetryOutbox(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	done, _ := fx.svc.OutboxItem(ctx, item.ID)
	if done.State != store.OutboxSent || len(fx.smtp.Submissions()) != 1 {
		t.Fatalf("after manual retry = %+v, subs %d", done, len(fx.smtp.Submissions()))
	}
}

// TestAmbiguousSendParksUncertain: DATA-phase drop parks the item as
// uncertain; automatic passes never touch it; manual retry sends once.
func TestAmbiguousSendParksUncertain(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	fx.smtp.SetDropData(true)
	item, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "不确定", Body: "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	parked, _ := fx.svc.OutboxItem(ctx, item.ID)
	if parked.State != store.OutboxUncertain {
		t.Fatalf("parked = %+v, want uncertain", parked)
	}
	fx.smtp.SetDropData(false)
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	if subs := fx.smtp.Submissions(); len(subs) != 0 {
		t.Fatalf("uncertain item auto-resent: %+v", subs)
	}
	if err := fx.svc.RetryOutbox(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	done, _ := fx.svc.OutboxItem(ctx, item.ID)
	if done.State != store.OutboxSent || len(fx.smtp.Submissions()) != 1 {
		t.Fatalf("after confirmed retry = %+v", done)
	}
}

// flakyAppendSender fails the first Append, then delegates.
type flakyAppendSender struct {
	provider.Sender
	failures int
}

func (f *flakyAppendSender) Append(ctx context.Context, s mail.Settings,
	secret, folder string, flags []string, raw []byte) (uint32, error) {
	if f.failures > 0 {
		f.failures--
		return 0, errors.New("append refused")
	}
	return f.Sender.Append(ctx, s, secret, folder, flags, raw)
}

// TestSentAppendRetryNeverResends: SMTP success + APPEND failure keeps
// state sent; the retry pass only APPENDs, SMTP sees exactly one copy.
func TestSentAppendRetryNeverResends(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	flaky := &flakyAppendSender{Sender: fx.svc.syncer.(provider.Sender), failures: 1}
	fx.svc.Sender = flaky
	item, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com",
		Subject: "append 会失败一次", Body: "body",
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
	// Make the APPEND retry due and run again.
	if err := fx.svc.store.FinishOutbox(item.ID, store.OutboxSent,
		sent.LastError, time.Now().UnixMilli()-1, false); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	done, _ := fx.svc.OutboxItem(ctx, item.ID)
	if !done.SentAppended || len(fx.smtp.Submissions()) != 1 ||
		len(fx.imap.FolderMsgs("Sent")) != 1 {
		t.Fatalf("after append retry = %+v, subs %d, sent %d",
			done, len(fx.smtp.Submissions()), len(fx.imap.FolderMsgs("Sent")))
	}
}

// TestRecoverSendingMarksUncertain: a leftover sending row (process
// died mid-DATA) becomes uncertain, never queued again automatically.
func TestRecoverSendingMarksUncertain(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	item, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID: fx.account.ID, To: "alice@example.com", Subject: "x", Body: "y",
	})
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := fx.svc.store.ClaimOutbox(item.ID); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	if n, err := fx.svc.store.RecoverSending(); err != nil || n != 1 {
		t.Fatalf("recover = %d, %v", n, err)
	}
	got, _ := fx.svc.OutboxItem(ctx, item.ID)
	if got.State != store.OutboxUncertain {
		t.Fatalf("recovered = %+v", got)
	}
	if err := fx.svc.ProcessOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	if subs := fx.smtp.Submissions(); len(subs) != 0 {
		t.Fatalf("recovered item auto-sent: %+v", subs)
	}
}

// TestQueueSendValidation: bad addresses and empty recipients fail
// before anything is queued.
func TestQueueSendValidation(t *testing.T) {
	fx := newSendFixture(t)
	ctx := context.Background()
	if _, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID: fx.account.ID, To: "not-an-address", Subject: "x",
	}); err == nil {
		t.Fatal("bad address accepted")
	}
	if _, err := fx.svc.QueueSend(ctx, DraftInput{
		AccountID: fx.account.ID, Subject: "x",
	}); err == nil {
		t.Fatal("empty recipients accepted")
	}
	if pending, _ := fx.svc.Outbox(ctx, 0); len(pending) != 0 {
		t.Fatalf("invalid mail queued: %+v", pending)
	}
}
