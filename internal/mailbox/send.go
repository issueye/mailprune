package mailbox

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/store"
)

// maxSendAttempts caps automatic backoff retries. Manual retry resets
// the counter. Ambiguous (DATA-phase) failures never auto-retry at all.
const maxSendAttempts = 5

func (s *Service) sender() (provider.Sender, error) {
	if s.Sender != nil {
		return s.Sender, nil
	}
	sender, ok := s.syncer.(provider.Sender)
	if !ok || sender == nil {
		return nil, fmt.Errorf("发信未配置")
	}
	return sender, nil
}

// specialFolder resolves a special-use folder's server name from the
// synced folder list, falling back to a LIST, then to the conventional
// English name.
func (s *Service) specialFolder(ctx context.Context, account store.Account,
	secret string, special mail.SpecialUse, fallback string) string {
	if folders, err := s.store.ListFolders(account.ID); err == nil {
		for _, f := range folders {
			if f.Folder.Special == special {
				return f.Folder.Name
			}
		}
	}
	if s.tester != nil {
		if folders, err := s.tester.TestIMAP(ctx, account.Settings, secret); err == nil {
			allMail := ""
			for _, f := range folders {
				if f.Special == special && !f.Excluded {
					return f.Name
				}
				if f.Special == mail.SpecialAll {
					allMail = f.Name
				}
			}
			// Label-based servers have no archive folder; all-mail
			// is the archive target there.
			if special == mail.SpecialArchive && allMail != "" {
				return allMail
			}
		}
	}
	return fallback
}

// SaveDraft stores a draft locally first (autosave never waits on the
// network), then best-effort syncs it to the Drafts folder. A sync
// failure leaves the draft dirty for the next round, not lost.
func (s *Service) SaveDraft(ctx context.Context, input DraftInput) (store.Draft, error) {
	if _, err := s.store.GetAccount(input.AccountID); err != nil {
		return store.Draft{}, err
	}
	// Validate addresses that are present; a draft may be incomplete.
	for _, list := range []string{input.To, input.Cc, input.Bcc} {
		if _, err := ParseAddresses(list); err != nil {
			return store.Draft{}, err
		}
	}
	// Switching the From account mid-draft starts a fresh draft; the
	// old account's server copy must not be hijacked or deleted.
	if input.ID != 0 {
		if prev, err := s.store.GetDraft(input.ID); err == nil &&
			prev.AccountID != input.AccountID {
			input.ID = 0
		}
	}
	draft, err := s.store.SaveDraft(store.Draft{
		ID: input.ID, AccountID: input.AccountID,
		To: input.To, Cc: input.Cc, Bcc: input.Bcc,
		Subject: input.Subject, Body: input.Body,
		InReplyTo: input.InReplyTo, References: input.References,
		Attachments: input.Attachments,
	})
	if err != nil {
		return store.Draft{}, err
	}
	// The update leaves remote_folder/remote_uid untouched, so draft
	// still names the previous server copy for syncDraft to delete.
	if err := s.syncDraft(ctx, draft); err != nil {
		s.log.Warn("Draft sync deferred", map[string]any{
			"draft": draft.ID, "error": err.Error()})
	}
	return s.store.GetDraft(draft.ID)
}

// syncDraft APPENDs the current draft to the Drafts folder and deletes
// the previous server copy. Local state stays authoritative.
func (s *Service) syncDraft(ctx context.Context, draft store.Draft) error {
	sender, err := s.sender()
	if err != nil {
		return err
	}
	account, err := s.store.GetAccount(draft.AccountID)
	if err != nil {
		return err
	}
	secret, err := s.credential(ctx, draft.AccountID)
	if err != nil {
		return err
	}
	out, err := s.outgoing(account, DraftInput{
		ID: draft.ID, AccountID: draft.AccountID, To: draft.To, Cc: draft.Cc,
		Bcc: draft.Bcc, Subject: draft.Subject, Body: draft.Body,
		InReplyTo: draft.InReplyTo, References: draft.References,
		Attachments: draft.Attachments,
	})
	if err != nil {
		return err
	}
	raw, _, err := buildMIME(out, true)
	if err != nil {
		return err
	}
	folder := s.specialFolder(ctx, account, secret, mail.SpecialDrafts, "Drafts")
	uid, err := sender.Append(ctx, account.Settings, secret, folder,
		[]string{`\Draft`}, raw)
	if err != nil && s.handleAuthFailure(ctx, draft.AccountID, err) {
		if fresh, credErr := s.credential(ctx, draft.AccountID); credErr == nil {
			secret = fresh
			uid, err = sender.Append(ctx, account.Settings, secret, folder,
				[]string{`\Draft`}, raw)
		}
	}
	if err != nil {
		return err
	}
	if draft.RemoteUID != 0 && draft.RemoteFolder != "" &&
		!(draft.RemoteFolder == folder && draft.RemoteUID == uid) {
		// Best effort: a leftover old copy is untidy, not incorrect —
		// the local draft and the new APPEND are the truth.
		if err := sender.DeleteMessage(ctx, account.Settings, secret,
			draft.RemoteFolder, draft.RemoteUID); err != nil {
			s.log.Warn("Old draft copy not deleted", map[string]any{
				"draft": draft.ID, "error": err.Error()})
		}
	}
	alive, err := s.store.MarkDraftSynced(draft.ID, folder, uid, draft.UpdatedAt)
	if err != nil {
		return err
	}
	if !alive {
		// The draft was deleted (or sent) while the APPEND was in
		// flight: remove the copy just appended so no server-side
		// draft is left behind.
		if err := sender.DeleteMessage(ctx, account.Settings, secret, folder, uid); err != nil {
			s.log.Warn("Orphan draft copy not deleted", map[string]any{
				"draft": draft.ID, "error": err.Error()})
		}
	}
	return nil
}

// SyncDirtyDrafts retries server sync for dirty drafts (called after a
// successful account sync, when connectivity is proven).
func (s *Service) SyncDirtyDrafts(ctx context.Context, accountID int64) {
	drafts, err := s.store.DirtyDrafts(accountID)
	if err != nil {
		return
	}
	for _, draft := range drafts {
		if ctx.Err() != nil {
			return
		}
		if err := s.syncDraft(ctx, draft); err != nil {
			s.log.Warn("Draft sync deferred", map[string]any{
				"draft": draft.ID, "error": err.Error()})
			return
		}
	}
}

// Drafts lists local drafts; accountID 0 is all accounts.
func (s *Service) Drafts(ctx context.Context, accountID int64) ([]store.Draft, error) {
	return s.store.ListDrafts(accountID)
}

// DeleteDraft removes a draft locally and best-effort on the server.
func (s *Service) DeleteDraft(ctx context.Context, id int64) error {
	draft, err := s.store.GetDraft(id)
	if err != nil {
		return err
	}
	if err := s.store.DeleteDraft(id); err != nil {
		return err
	}
	if draft.RemoteUID != 0 && draft.RemoteFolder != "" {
		if sender, err := s.sender(); err == nil {
			if account, err := s.store.GetAccount(draft.AccountID); err == nil {
				if secret, err := s.credential(ctx, draft.AccountID); err == nil {
					_ = sender.DeleteMessage(ctx, account.Settings, secret,
						draft.RemoteFolder, draft.RemoteUID)
				}
			}
		}
	}
	return nil
}

// QueueSend validates, builds both raw copies and enqueues. Delivery
// happens in ProcessOutbox (kicked immediately, retried with backoff);
// the linked draft is removed only after confirmed delivery.
func (s *Service) QueueSend(ctx context.Context, input DraftInput) (store.OutboxItem, error) {
	account, err := s.store.GetAccount(input.AccountID)
	if err != nil {
		return store.OutboxItem{}, err
	}
	out, err := s.outgoing(account, input)
	if err != nil {
		return store.OutboxItem{}, err
	}
	if len(out.To)+len(out.Cc)+len(out.Bcc) == 0 {
		return store.OutboxItem{}, fmt.Errorf("请填写至少一个收件人")
	}
	rawSend, messageID, err := buildMIME(out, false)
	if err != nil {
		return store.OutboxItem{}, err
	}
	out.MessageID = messageID
	rawSent, _, err := buildMIME(out, true)
	if err != nil {
		return store.OutboxItem{}, err
	}
	var rcpts []string
	for _, list := range [][]mail.Address{out.To, out.Cc, out.Bcc} {
		for _, addr := range list {
			rcpts = append(rcpts, addr.Addr)
		}
	}
	draftID := input.ID
	if draftID != 0 {
		if prev, err := s.store.GetDraft(draftID); err != nil ||
			prev.AccountID != input.AccountID {
			draftID = 0
		}
	}
	item, err := s.store.EnqueueOutbox(store.OutboxItem{
		AccountID:  input.AccountID,
		DraftID:    draftID,
		MessageID:  messageID,
		Subject:    out.Subject,
		Recipients: strings.Join(rcpts, ", "),
		RawSend:    rawSend,
		RawSent:    rawSent,
	})
	if err != nil {
		return store.OutboxItem{}, err
	}
	s.kickOutbox()
	return item, nil
}

// kickOutbox processes the queue in the background when the engine is
// running; without an engine the caller drives ProcessOutbox itself.
func (s *Service) kickOutbox() {
	s.mu.Lock()
	ctx := s.engineCtx
	s.mu.Unlock()
	if ctx == nil {
		return
	}
	go func() { _ = s.ProcessOutbox(ctx) }()
}

func backoff(attempts int) time.Duration {
	// 30s, 1m, 2m, 4m, 8m — capped well under the poll cadence scale.
	d := 30 * time.Second << max(0, attempts-1)
	if d > 15*time.Minute {
		d = 15 * time.Minute
	}
	return d
}

// ProcessOutbox delivers every due item once. Safe to call repeatedly
// and concurrently: ClaimOutbox is the duplicate-send guard.
func (s *Service) ProcessOutbox(ctx context.Context) error {
	_ = s.store.PurgeSentRaw()
	items, err := s.store.DueOutbox(time.Now().UnixMilli())
	if err != nil {
		return err
	}
	for _, item := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.processItem(ctx, item)
	}
	return nil
}

// sentAppendLease bounds one Sent APPEND claim; the provider timeout
// is well inside it.
const sentAppendLease = 2 * time.Minute

func (s *Service) processItem(ctx context.Context, item store.OutboxItem) {
	// Re-read: the due list may be stale (a concurrent pass may have
	// sent or appended this item already). State decides everything.
	fresh, err := s.store.GetOutbox(item.ID)
	if err != nil {
		return
	}
	item = fresh
	switch item.State {
	case store.OutboxQueued, store.OutboxFailed, store.OutboxSent:
	default: // sending (claimed elsewhere) / uncertain (human only)
		return
	}
	if item.State == store.OutboxSent && item.SentAppended {
		_ = s.store.PurgeSentRaw()
		return
	}
	// setupErr records a pre-delivery setup failure without ever
	// downgrading a sent item to failed: a delivered message whose
	// Sent APPEND is outstanding stays sent (append retry only) even
	// when the account, credential or sender is currently broken.
	setupErr := func(err error) {
		if item.State == store.OutboxSent {
			next := time.Now().Add(backoff(max(1, item.Attempts))).UnixMilli()
			_ = s.store.FinishOutbox(item.ID, store.OutboxSent,
				"已发送，但保存到已发送待重试："+err.Error(), next, false)
			return
		}
		_ = s.store.FinishOutbox(item.ID, store.OutboxFailed,
			err.Error(), 0, item.SentAppended)
	}
	account, err := s.store.GetAccount(item.AccountID)
	if err != nil {
		setupErr(fmt.Errorf("账号不存在"))
		return
	}
	secret, err := s.credential(ctx, item.AccountID)
	if err != nil {
		setupErr(err)
		return
	}
	sender, err := s.sender()
	if err != nil {
		setupErr(err)
		return
	}

	if item.State == store.OutboxSent {
		// Delivered already; only the Sent APPEND is outstanding.
		// Never resend.
		if s.appendSent(ctx, sender, account, secret, item) && item.DraftID != 0 {
			_ = s.DeleteDraft(ctx, item.DraftID)
		}
		return
	}

	claimed, err := s.store.ClaimOutbox(item.ID)
	if err != nil || !claimed {
		return
	}
	item.Attempts++
	rcpts := strings.Split(item.Recipients, ", ")
	sendErr := sender.Send(ctx, account.Settings, secret,
		account.Settings.Email, rcpts, item.RawSend)
	if sendErr != nil && provider.IsAuthError(sendErr) {
		// Revoked access token: clear + refresh now so the queued
		// retry presents a fresh token (or NeedsReauth surfaces).
		// The message was not delivered (auth precedes DATA).
		s.handleAuthFailure(ctx, item.AccountID, sendErr)
	}
	if sendErr != nil {
		if provider.IsAmbiguousSend(sendErr) {
			// May already be delivered: park it for a human.
			_ = s.store.FinishOutbox(item.ID, store.OutboxUncertain,
				sendErr.Error(), 0, false)
			s.log.Warn("Send uncertain", map[string]any{
				"email": account.Settings.Email, "error": sendErr.Error()})
			return
		}
		next := int64(0)
		if item.Attempts < maxSendAttempts {
			next = time.Now().Add(backoff(item.Attempts)).UnixMilli()
		}
		_ = s.store.FinishOutbox(item.ID, store.OutboxFailed,
			sendErr.Error(), next, false)
		s.log.Warn("Send failed", map[string]any{
			"email": account.Settings.Email, "attempts": item.Attempts,
			"error": sendErr.Error()})
		return
	}

	// Delivered. Record sent before APPEND so a crash here can never
	// cause a resend; APPEND failure retries the APPEND only.
	_ = s.store.FinishOutbox(item.ID, store.OutboxSent, "", 0, false)
	item.State = store.OutboxSent
	if s.appendSent(ctx, sender, account, secret, item) && item.DraftID != 0 {
		_ = s.DeleteDraft(ctx, item.DraftID)
	}
	s.log.Info("Mail sent", map[string]any{
		"email": account.Settings.Email, "subject": item.Subject})
}

// appendSent APPENDs the Sent copy under a claim, so concurrent
// processors cannot each append one. It reports whether this call
// held the claim (and therefore owns follow-up like draft deletion).
func (s *Service) appendSent(ctx context.Context, sender provider.Sender,
	account store.Account, secret string, item store.OutboxItem) bool {
	claimed, err := s.store.ClaimSentAppend(item.ID,
		time.Now().UnixMilli(), sentAppendLease.Milliseconds())
	if err != nil || !claimed {
		return false
	}
	folder := s.specialFolder(ctx, account, secret, mail.SpecialSent, "Sent")
	if _, err := sender.Append(ctx, account.Settings, secret, folder,
		[]string{`\Seen`}, item.RawSent); err != nil {
		if provider.IsAuthError(err) {
			s.handleAuthFailure(ctx, account.ID, err)
		}
		next := time.Now().Add(backoff(max(1, item.Attempts))).UnixMilli()
		_ = s.store.FinishOutbox(item.ID, store.OutboxSent,
			"已发送，但保存到已发送失败："+err.Error(), next, false)
		s.log.Warn("Sent append failed", map[string]any{
			"email": account.Settings.Email, "error": err.Error()})
		return true
	}
	_ = s.store.FinishOutbox(item.ID, store.OutboxSent, "", 0, true)
	return true
}

// Outbox lists pending items; accountID 0 is all accounts.
func (s *Service) Outbox(ctx context.Context, accountID int64) ([]store.OutboxItem, error) {
	return s.store.ListOutbox(accountID)
}

// OutboxPending is the badge count: everything not fully done.
func (s *Service) OutboxPending() int {
	counts, err := s.store.OutboxCounts()
	if err != nil {
		return 0
	}
	n := 0
	for _, c := range counts {
		n += c
	}
	return n
}

// RetryOutbox manually requeues a failed/uncertain item and kicks the
// queue. For uncertain items the UI must warn about possible duplicates
// before calling this.
func (s *Service) RetryOutbox(ctx context.Context, id int64) error {
	if err := s.store.RetryOutbox(id); err != nil {
		return err
	}
	s.kickOutbox()
	return nil
}

// DiscardOutbox deletes a queued/failed/uncertain item.
func (s *Service) DiscardOutbox(ctx context.Context, id int64) error {
	return s.store.DeleteOutbox(id)
}

// outboxLoop retries due items on a ticker while the engine runs.
func (s *Service) outboxLoop(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		_ = s.ProcessOutbox(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// OutboxItem returns one queue item (post-send state check for the UI).
func (s *Service) OutboxItem(ctx context.Context, id int64) (store.OutboxItem, error) {
	return s.store.GetOutbox(id)
}
