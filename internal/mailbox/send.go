package mailbox

import (
	"context"
	"errors"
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
	account, err := s.store.GetAccount(input.AccountID)
	if err != nil {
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
	messageID := ""
	if input.ID != 0 {
		if prev, err := s.store.GetDraft(input.ID); err == nil {
			if prev.AccountID != input.AccountID {
				input.ID = 0
			} else {
				messageID = prev.MessageID
			}
		}
	}
	if messageID == "" {
		// One stable identity for every server copy of this draft.
		messageID = newMessageID(account.Settings.Email)
	}
	draft, err := s.store.SaveDraft(store.Draft{
		ID: input.ID, AccountID: input.AccountID,
		To: input.To, Cc: input.Cc, Bcc: input.Bcc,
		Subject: input.Subject, Body: input.Body,
		InReplyTo: input.InReplyTo, References: input.References,
		Attachments: input.Attachments, MessageID: messageID,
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
// the previous server copy. Local state stays authoritative. It
// serializes per draft: autosave, the post-sync dirty sweep and a
// delete racing each other must not APPEND duplicate copies or
// delete a copy the other just made current.
func (s *Service) syncDraft(ctx context.Context, draft store.Draft) error {
	unlock := s.draftLocks.lock(draft.ID)
	defer unlock()
	// Re-read under the lock: the caller's snapshot may be stale
	// (already synced by a racing autosave, edited since, or
	// deleted). A clean draft with a server copy needs no APPEND.
	fresh, err := s.store.GetDraft(draft.ID)
	if err != nil {
		return nil // deleted meanwhile; nothing to sync
	}
	draft = fresh
	if !draft.Dirty && draft.RemoteUID != 0 {
		return nil
	}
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
	out.MessageID = draft.MessageID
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
		// The old copy must go; if the delete fails it is
		// tombstoned and retried after the next sync instead of
		// lingering as an orphan duplicate in Drafts.
		if err := sender.DeleteMessage(ctx, account.Settings, secret,
			draft.RemoteFolder, draft.RemoteUID); err != nil {
			_ = s.store.AddDraftTombstone(draft.AccountID,
				draft.RemoteFolder, draft.RemoteUID)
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
		// draft is left behind (tombstoned if that delete fails).
		if err := sender.DeleteMessage(ctx, account.Settings, secret, folder, uid); err != nil {
			_ = s.store.AddDraftTombstone(draft.AccountID, folder, uid)
			s.log.Warn("Orphan draft copy not deleted", map[string]any{
				"draft": draft.ID, "error": err.Error()})
		}
	}
	return nil
}

// SyncDirtyDrafts retries server sync for dirty drafts (called after a
// successful account sync, when connectivity is proven).
func (s *Service) SyncDirtyDrafts(ctx context.Context, accountID int64) {
	s.cleanDraftTombstones(ctx, accountID)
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

// cleanDraftTombstones retries owed server-draft deletions (draft
// deleted locally while offline, old copy delete failed, …) now
// that connectivity is proven. Failures stay tombstoned for the
// next round; the copies stay hidden from the drafts list.
func (s *Service) cleanDraftTombstones(ctx context.Context, accountID int64) {
	tombs, err := s.store.DraftTombstones(accountID)
	if err != nil || len(tombs) == 0 {
		return
	}
	sender, err := s.sender()
	if err != nil {
		return
	}
	account, err := s.store.GetAccount(accountID)
	if err != nil {
		return
	}
	secret, err := s.credential(ctx, accountID)
	if err != nil {
		return
	}
	for _, tomb := range tombs {
		if ctx.Err() != nil {
			return
		}
		if err := sender.DeleteMessage(ctx, account.Settings, secret,
			tomb.FolderName, tomb.UID); err != nil {
			s.log.Warn("Draft tombstone cleanup deferred", map[string]any{
				"account": accountID, "error": err.Error()})
			return
		}
		_ = s.store.ClearDraftTombstone(tomb.AccountID, tomb.FolderName, tomb.UID)
	}
}

// DraftTombstones lists owed server-draft deletions so the UI can
// hide those copies; accountID 0 is all accounts.
func (s *Service) DraftTombstones(ctx context.Context, accountID int64) ([]store.DraftTombstone, error) {
	return s.store.DraftTombstones(accountID)
}

// Drafts lists local drafts; accountID 0 is all accounts.
func (s *Service) Drafts(ctx context.Context, accountID int64) ([]store.Draft, error) {
	return s.store.ListDrafts(accountID)
}

// DeleteDraft removes a draft locally and on the server. It
// serializes with syncDraft for the same draft, so it always sees
// (and deletes) the current server copy, never a stale one while a
// newer copy lands behind it. A remote delete that cannot be
// confirmed (offline) is tombstoned and retried after sync; the
// copy stays hidden meanwhile instead of resurfacing as an orphan.
func (s *Service) DeleteDraft(ctx context.Context, id int64) error {
	unlock := s.draftLocks.lock(id)
	defer unlock()
	draft, err := s.store.GetDraft(id)
	if err != nil {
		return err
	}
	if err := s.store.DeleteDraft(id); err != nil {
		return err
	}
	s.deleteRemoteDraft(ctx, draft)
	return nil
}

// deleteRemoteDraft deletes a draft's server copy, tombstoning it
// when the delete cannot be confirmed.
func (s *Service) deleteRemoteDraft(ctx context.Context, draft store.Draft) {
	if draft.RemoteUID == 0 || draft.RemoteFolder == "" {
		return
	}
	sender, err := s.sender()
	if err == nil {
		var account store.Account
		if account, err = s.store.GetAccount(draft.AccountID); err == nil {
			var secret string
			if secret, err = s.credential(ctx, draft.AccountID); err == nil {
				err = sender.DeleteMessage(ctx, account.Settings, secret,
					draft.RemoteFolder, draft.RemoteUID)
			}
		}
	}
	if err != nil {
		_ = s.store.AddDraftTombstone(draft.AccountID,
			draft.RemoteFolder, draft.RemoteUID)
		s.log.Warn("Draft server copy deletion deferred", map[string]any{
			"draft": draft.ID, "error": err.Error()})
		return
	}
	_ = s.store.ClearDraftTombstone(draft.AccountID,
		draft.RemoteFolder, draft.RemoteUID)
}

// deleteDraftAfterSend removes the draft a delivered message came
// from — but only if it was not edited after the send was queued.
// Newer edits are a live draft again and must survive delivery.
func (s *Service) deleteDraftAfterSend(ctx context.Context, draftID, queuedUpdatedAt int64) {
	if draftID == 0 {
		return
	}
	unlock := s.draftLocks.lock(draftID)
	defer unlock()
	draft, err := s.store.GetDraft(draftID)
	if err != nil {
		return
	}
	deleted, err := s.store.DeleteDraftIfUnchanged(draftID, queuedUpdatedAt)
	if err != nil || !deleted {
		if err == nil {
			s.log.Info("Draft edited after queueing; kept after send",
				map[string]any{"draft": draftID})
		}
		return
	}
	s.deleteRemoteDraft(ctx, draft)
}

// OpenRemoteDraft opens a Drafts-folder message (typically created
// by another client) for editing: it links a local draft to the
// server copy — reopening the same copy returns the same local
// draft — carrying To/Cc/Bcc, subject, body and attachments.
// Saving then replaces the server copy through the normal draft
// sync. Attachment failures ride in the returned note. The body is
// the text form; an HTML-only draft loses its markup (the client
// has no HTML editor).
func (s *Service) OpenRemoteDraft(ctx context.Context, messageID int64) (DraftInput, string, error) {
	message, err := s.store.GetMessageSummary(messageID)
	if err != nil {
		return DraftInput{}, "", err
	}
	if message.FolderSpecial != mail.SpecialDrafts {
		return DraftInput{}, "", fmt.Errorf("这封邮件不在草稿箱中")
	}
	if existing, err := s.store.DraftByRemote(message.AccountID,
		message.FolderName, message.Message.UID); err == nil {
		return draftInputOf(existing), "", nil
	}
	fresh, err := s.EnsureBody(ctx, messageID)
	if err != nil {
		// Offline with no body yet: still open with the envelope;
		// the note says the body could not be loaded.
		fresh = message
	}
	var notes []string
	if err != nil {
		notes = append(notes, "正文未能拉取（离线？）："+err.Error())
	}
	var attachments []store.DraftAttachment
	for _, att := range fresh.Attachments {
		downloaded, err := s.DownloadAttachment(ctx, att.ID)
		if err != nil {
			notes = append(notes, "附件 "+att.Meta.Filename+" 未能带上："+err.Error())
			continue
		}
		attachments = append(attachments, store.DraftAttachment{
			Filename:    att.Meta.Filename,
			MimeType:    att.Meta.MimeType,
			Size:        downloaded.Meta.Size,
			SHA256:      downloaded.SHA256,
			StoragePath: downloaded.StoragePath,
		})
	}
	draft, err := s.store.InsertDraftLink(store.Draft{
		AccountID:    message.AccountID,
		To:           fresh.Message.ToAddrs,
		Cc:           fresh.Message.CcAddrs,
		Bcc:          fresh.Message.BccAddrs,
		Subject:      fresh.Message.Subject,
		Body:         fresh.Message.BodyText,
		References:   fresh.Message.References,
		Attachments:  attachments,
		RemoteFolder: message.FolderName,
		RemoteUID:    message.Message.UID,
		MessageID:    fresh.Message.MessageID,
	})
	if err != nil {
		return DraftInput{}, "", err
	}
	return draftInputOf(draft), strings.Join(notes, "；"), nil
}

func draftInputOf(draft store.Draft) DraftInput {
	return DraftInput{
		ID: draft.ID, AccountID: draft.AccountID,
		To: draft.To, Cc: draft.Cc, Bcc: draft.Bcc,
		Subject: draft.Subject, Body: draft.Body,
		InReplyTo: draft.InReplyTo, References: draft.References,
		Attachments: draft.Attachments,
	}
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
	var draftUpdatedAt int64
	if draftID != 0 {
		if prev, err := s.store.GetDraft(draftID); err != nil ||
			prev.AccountID != input.AccountID {
			draftID = 0
		} else {
			// Snapshot: delivery deletes the draft only if it
			// was not edited after this queueing.
			draftUpdatedAt = prev.UpdatedAt
		}
	}
	item, err := s.store.EnqueueOutbox(store.OutboxItem{
		AccountID:      input.AccountID,
		DraftID:        draftID,
		DraftUpdatedAt: draftUpdatedAt,
		MessageID:      messageID,
		Subject:        out.Subject,
		Recipients:     strings.Join(rcpts, ", "),
		RawSend:        rawSend,
		RawSent:        rawSent,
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
	accounts := map[int64]bool{}
	for _, item := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.processItem(ctx, item)
		accounts[item.AccountID] = true
	}
	for accountID := range accounts {
		s.notifyStateChanged(accountID)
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
	setupErr := func(err error, retryable bool) {
		if item.State == store.OutboxSent {
			next := time.Now().Add(backoff(max(1, item.Attempts))).UnixMilli()
			_ = s.store.FinishOutbox(item.ID, store.OutboxSent,
				"已发送，但保存到已发送待重试："+err.Error(), next, false)
			return
		}
		// A transient setup failure (offline token refresh) keeps
		// its automatic retry; a permanent one (account gone,
		// decrypt mismatch) parks for a human instead of looping.
		next := int64(0)
		if retryable {
			next = time.Now().Add(connRetryDelay).UnixMilli()
		}
		_ = s.store.FinishOutbox(item.ID, store.OutboxFailed,
			err.Error(), next, item.SentAppended)
	}
	account, err := s.store.GetAccount(item.AccountID)
	if err != nil {
		setupErr(fmt.Errorf("账号不存在"), false)
		return
	}
	secret, err := s.credential(ctx, item.AccountID)
	if err != nil {
		setupErr(err, !errors.Is(err, store.ErrDecrypt) &&
			!errors.Is(err, ErrNeedsReauth))
		return
	}
	sender, err := s.sender()
	if err != nil {
		setupErr(err, false)
		return
	}

	if item.State == store.OutboxSent {
		// Delivered already; only the Sent APPEND is outstanding.
		// Never resend.
		if s.appendSent(ctx, sender, account, secret, item) {
			s.deleteDraftAfterSend(ctx, item.DraftID, item.DraftUpdatedAt)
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
		if provider.IsConnectionSend(sendErr) {
			// Offline: the server was never reached, so this
			// does not count as an attempt and the automatic
			// retry budget survives any offline stretch.
			next := time.Now().Add(connRetryDelay).UnixMilli()
			_ = s.store.RequeueOutboxOffline(item.ID, sendErr.Error(), next)
			s.log.Warn("Send deferred (offline)", map[string]any{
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
	if s.appendSent(ctx, sender, account, secret, item) {
		s.deleteDraftAfterSend(ctx, item.DraftID, item.DraftUpdatedAt)
	}
	// No subject in the log: subjects are mail content.
	s.log.Info("Mail sent", map[string]any{
		"email": account.Settings.Email, "outbox": item.ID})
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
