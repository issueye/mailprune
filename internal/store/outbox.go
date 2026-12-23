package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// DraftAttachment references one compose attachment already copied into
// the content-addressed attachments directory.
type DraftAttachment struct {
	Filename    string
	MimeType    string
	Size        int64
	SHA256      string
	StoragePath string // relative to attachments dir
}

// Draft is one locally stored draft. Dirty means the server copy in
// RemoteFolder/RemoteUID is stale (or absent) and needs re-APPEND.
type Draft struct {
	ID           int64
	AccountID    int64
	To           string
	Cc           string
	Bcc          string
	Subject      string
	Body         string
	InReplyTo    string
	References   string
	Attachments  []DraftAttachment
	RemoteFolder string
	RemoteUID    uint32
	// MessageID is the stable Message-ID of the server copy, so
	// re-APPENDs keep one identity instead of minting a new one
	// per save.
	MessageID string
	Dirty     bool
	CreatedAt int64
	UpdatedAt int64
}

const draftColumns = `id, account_id, to_addrs, cc_addrs, bcc_addrs, subject,
	body, in_reply_to, references_hdr, attachments_json, remote_folder,
	remote_uid, dirty, created_at, updated_at, message_id`

func scanDraft(row interface{ Scan(...any) error }) (Draft, error) {
	var d Draft
	var attachments string
	var dirty int
	err := row.Scan(&d.ID, &d.AccountID, &d.To, &d.Cc, &d.Bcc, &d.Subject,
		&d.Body, &d.InReplyTo, &d.References, &attachments, &d.RemoteFolder,
		&d.RemoteUID, &dirty, &d.CreatedAt, &d.UpdatedAt, &d.MessageID)
	if errors.Is(err, sql.ErrNoRows) {
		return Draft{}, ErrNotFound
	}
	if err != nil {
		return Draft{}, err
	}
	d.Dirty = dirty != 0
	_ = json.Unmarshal([]byte(attachments), &d.Attachments)
	if d.Attachments == nil {
		d.Attachments = []DraftAttachment{}
	}
	return d, nil
}

// SaveDraft inserts (ID 0) or updates a draft, always marking it dirty:
// the server copy is reconciled by the mailbox layer afterwards.
func (s *Store) SaveDraft(d Draft) (Draft, error) {
	attachments, _ := json.Marshal(d.Attachments)
	if d.Attachments == nil {
		attachments = []byte("[]")
	}
	now := time.Now().UnixMilli()
	if d.ID == 0 {
		res, err := s.db.Exec(`INSERT INTO drafts
			(account_id, to_addrs, cc_addrs, bcc_addrs, subject, body,
			 in_reply_to, references_hdr, attachments_json, remote_folder,
			 remote_uid, dirty, created_at, updated_at, message_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			d.AccountID, d.To, d.Cc, d.Bcc, d.Subject, d.Body,
			d.InReplyTo, d.References, string(attachments), d.RemoteFolder,
			d.RemoteUID, now, now, d.MessageID)
		if err != nil {
			return Draft{}, fmt.Errorf("store: create draft: %w", err)
		}
		id, _ := res.LastInsertId()
		return s.GetDraft(id)
	}
	res, err := s.db.Exec(`UPDATE drafts SET account_id=?, to_addrs=?, cc_addrs=?,
		bcc_addrs=?, subject=?, body=?, in_reply_to=?, references_hdr=?,
		attachments_json=?, dirty=1, updated_at=?,
		message_id=CASE WHEN ? != '' THEN ? ELSE message_id END WHERE id=?`,
		d.AccountID, d.To, d.Cc, d.Bcc, d.Subject, d.Body,
		d.InReplyTo, d.References, string(attachments), now,
		d.MessageID, d.MessageID, d.ID)
	if err != nil {
		return Draft{}, fmt.Errorf("store: update draft: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Draft{}, ErrNotFound
	}
	return s.GetDraft(d.ID)
}

// GetDraft returns one draft.
func (s *Store) GetDraft(id int64) (Draft, error) {
	return scanDraft(s.db.QueryRow(`SELECT `+draftColumns+` FROM drafts WHERE id=?`, id))
}

// ListDrafts returns drafts newest-edited first; accountID 0 is all.
func (s *Store) ListDrafts(accountID int64) ([]Draft, error) {
	query := `SELECT ` + draftColumns + ` FROM drafts`
	var args []any
	if accountID != 0 {
		query += ` WHERE account_id=?`
		args = append(args, accountID)
	}
	query += ` ORDER BY updated_at DESC, id DESC`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Draft{}
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DirtyDrafts returns drafts whose server copy is stale.
func (s *Store) DirtyDrafts(accountID int64) ([]Draft, error) {
	rows, err := s.db.Query(`SELECT `+draftColumns+` FROM drafts
		WHERE dirty=1 AND (?=0 OR account_id=?) ORDER BY updated_at`, accountID, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Draft{}
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// MarkDraftSynced records the server copy and clears dirty, but only if
// the draft has not been edited since the APPEND started (updated_at
// guard), so a concurrent edit is never marked synced by mistake.
// False means the draft was deleted while the APPEND was in flight;
// the caller should remove the just-appended server copy.
func (s *Store) MarkDraftSynced(id int64, folder string, uid uint32, editedAt int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE drafts SET remote_folder=?, remote_uid=?,
		dirty=CASE WHEN updated_at=? THEN 0 ELSE 1 END WHERE id=?`,
		folder, uid, editedAt, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteDraft removes a local draft.
func (s *Store) DeleteDraft(id int64) error {
	res, err := s.db.Exec(`DELETE FROM drafts WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// InsertDraftLink stores a draft that already exists on the server
// (created by another client, opened here for editing) linked to its
// remote copy and not dirty: merely opening it must not APPEND a
// duplicate; the first edit marks it dirty and the next sync
// replaces the remote copy.
func (s *Store) InsertDraftLink(d Draft) (Draft, error) {
	attachments, _ := json.Marshal(d.Attachments)
	if d.Attachments == nil {
		attachments = []byte("[]")
	}
	now := time.Now().UnixMilli()
	res, err := s.db.Exec(`INSERT INTO drafts
		(account_id, to_addrs, cc_addrs, bcc_addrs, subject, body,
		 in_reply_to, references_hdr, attachments_json, remote_folder,
		 remote_uid, dirty, created_at, updated_at, message_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)`,
		d.AccountID, d.To, d.Cc, d.Bcc, d.Subject, d.Body,
		d.InReplyTo, d.References, string(attachments), d.RemoteFolder,
		d.RemoteUID, now, now, d.MessageID)
	if err != nil {
		return Draft{}, fmt.Errorf("store: link draft: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetDraft(id)
}

// DraftByRemote returns the local draft linked to one server copy,
// if any — reopening the same remote draft must not fork it.
func (s *Store) DraftByRemote(accountID int64, folder string, uid uint32) (Draft, error) {
	return scanDraft(s.db.QueryRow(`SELECT `+draftColumns+` FROM drafts
		WHERE account_id=? AND remote_folder=? AND remote_uid=? ORDER BY id LIMIT 1`,
		accountID, folder, uid))
}

// DeleteDraftIfUnchanged deletes a draft only when it has not been
// edited since updatedAt (the moment its send was queued). False
// means newer edits exist and the draft must survive delivery of
// the queued copy. updatedAt 0 (legacy queue rows) always deletes,
// matching the old behavior for items queued before the snapshot.
func (s *Store) DeleteDraftIfUnchanged(id, updatedAt int64) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM drafts WHERE id=?
		AND (?=0 OR updated_at=?)`, id, updatedAt, updatedAt)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DraftTombstone is a server draft copy whose deletion is still
// owed: the local draft is gone but the remote delete has not been
// confirmed (offline, transient failure). Retried after sync; the
// copy is hidden from the drafts list meanwhile so it does not
// resurface as an orphan.
type DraftTombstone struct {
	AccountID  int64
	FolderName string
	UID        uint32
}

// AddDraftTombstone records an owed remote draft deletion.
func (s *Store) AddDraftTombstone(accountID int64, folder string, uid uint32) error {
	if uid == 0 || folder == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO draft_tombstones
		(account_id, folder_name, uid, created_at) VALUES (?, ?, ?, ?)`,
		accountID, folder, uid, time.Now().UnixMilli())
	return err
}

// DraftTombstones lists owed deletions; accountID 0 is all accounts.
func (s *Store) DraftTombstones(accountID int64) ([]DraftTombstone, error) {
	rows, err := s.db.Query(`SELECT account_id, folder_name, uid
		FROM draft_tombstones WHERE (?=0 OR account_id=?)
		ORDER BY account_id, folder_name, uid`, accountID, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []DraftTombstone{}
	for rows.Next() {
		var tomb DraftTombstone
		if err := rows.Scan(&tomb.AccountID, &tomb.FolderName, &tomb.UID); err != nil {
			return nil, err
		}
		out = append(out, tomb)
	}
	return out, rows.Err()
}

// ClearDraftTombstone drops an owed deletion once confirmed.
func (s *Store) ClearDraftTombstone(accountID int64, folder string, uid uint32) error {
	_, err := s.db.Exec(`DELETE FROM draft_tombstones
		WHERE account_id=? AND folder_name=? AND uid=?`, accountID, folder, uid)
	return err
}

// OutboxState is one queued message's honest delivery state.
type OutboxState string

const (
	OutboxQueued    OutboxState = "queued"
	OutboxSending   OutboxState = "sending"
	OutboxFailed    OutboxState = "failed"
	OutboxUncertain OutboxState = "uncertain" // DATA interrupted: may be delivered
	OutboxSent      OutboxState = "sent"
)

// OutboxItem is one queued outgoing message with both raw copies:
// RawSend (no Bcc header) for SMTP, RawSent (with Bcc) for APPEND.
type OutboxItem struct {
	ID        int64
	AccountID int64
	DraftID   int64
	// DraftUpdatedAt snapshots the linked draft's updated_at at
	// queue time; delivery deletes the draft only if it still
	// matches, so edits made after queueing survive.
	DraftUpdatedAt int64
	MessageID      string
	Subject        string
	Recipients     string
	RawSend        []byte
	RawSent        []byte
	State          OutboxState
	Attempts       int
	LastError      string
	NextRetryAt    int64
	SentAppended   bool
	CreatedAt      int64
	UpdatedAt      int64
}

const outboxColumns = `id, account_id, draft_id, message_id, subject,
	recipients, raw_send, raw_sent, state, attempts, last_error,
	next_retry_at, sent_appended, created_at, updated_at, draft_updated_at`

func scanOutbox(row interface{ Scan(...any) error }) (OutboxItem, error) {
	var item OutboxItem
	var appended int
	err := row.Scan(&item.ID, &item.AccountID, &item.DraftID, &item.MessageID,
		&item.Subject, &item.Recipients, &item.RawSend, &item.RawSent,
		&item.State, &item.Attempts, &item.LastError, &item.NextRetryAt,
		&appended, &item.CreatedAt, &item.UpdatedAt, &item.DraftUpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return OutboxItem{}, ErrNotFound
	}
	item.SentAppended = appended != 0
	return item, err
}

// EnqueueOutbox inserts a queued message. For a draft-linked item it
// is idempotent while a previous enqueue for the same draft is still
// queued/sending: a double submit returns the existing item instead
// of queueing a second copy.
func (s *Store) EnqueueOutbox(item OutboxItem) (OutboxItem, error) {
	// Check-and-insert in one transaction: concurrent double submits
	// serialize on it instead of both passing the existence check.
	tx, err := s.db.Begin()
	if err != nil {
		return OutboxItem{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if item.DraftID != 0 {
		existing, err := scanOutbox(tx.QueryRow(`SELECT `+outboxColumns+`
			FROM outbox WHERE draft_id=? AND state IN ('queued', 'sending')
			ORDER BY id LIMIT 1`, item.DraftID))
		if err == nil {
			return existing, tx.Commit()
		} else if !errors.Is(err, ErrNotFound) {
			return OutboxItem{}, err
		}
	}
	now := time.Now().UnixMilli()
	res, err := tx.Exec(`INSERT INTO outbox
		(account_id, draft_id, message_id, subject, recipients, raw_send,
		 raw_sent, state, attempts, last_error, next_retry_at, sent_appended,
		 created_at, updated_at, draft_updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'queued', 0, '', 0, 0, ?, ?, ?)`,
		item.AccountID, item.DraftID, item.MessageID, item.Subject,
		item.Recipients, item.RawSend, item.RawSent, now, now,
		item.DraftUpdatedAt)
	if err != nil {
		return OutboxItem{}, fmt.Errorf("store: enqueue: %w", err)
	}
	id, _ := res.LastInsertId()
	created, err := scanOutbox(tx.QueryRow(
		`SELECT `+outboxColumns+` FROM outbox WHERE id=?`, id))
	if err != nil {
		return OutboxItem{}, err
	}
	return created, tx.Commit()
}

// GetOutbox returns one item.
func (s *Store) GetOutbox(id int64) (OutboxItem, error) {
	return scanOutbox(s.db.QueryRow(`SELECT `+outboxColumns+` FROM outbox WHERE id=?`, id))
}

// ListOutbox returns every item not yet fully done (sent+appended rows
// are kept for history but hidden), oldest first; accountID 0 is all.
func (s *Store) ListOutbox(accountID int64) ([]OutboxItem, error) {
	rows, err := s.db.Query(`SELECT `+outboxColumns+` FROM outbox
		WHERE (?=0 OR account_id=?)
		AND NOT (state='sent' AND sent_appended=1)
		ORDER BY created_at, id`, accountID, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []OutboxItem{}
	for rows.Next() {
		item, err := scanOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// OutboxCounts returns pending counts by state for the badge.
func (s *Store) OutboxCounts() (map[OutboxState]int, error) {
	rows, err := s.db.Query(`SELECT state, COUNT(*) FROM outbox
		WHERE NOT (state='sent' AND sent_appended=1) GROUP BY state`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[OutboxState]int{}
	for rows.Next() {
		var state OutboxState
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		out[state] = n
	}
	return out, rows.Err()
}

// DueOutbox returns items ready to process: queued, failed past their
// backoff, or sent-but-not-appended past their backoff (APPEND retry
// only, never a resend). Uncertain items are never due automatically.
func (s *Store) DueOutbox(nowMs int64) ([]OutboxItem, error) {
	rows, err := s.db.Query(`SELECT `+outboxColumns+` FROM outbox
		WHERE state='queued'
		   OR (state='failed' AND next_retry_at>0 AND next_retry_at<=?)
		   OR (state='sent' AND sent_appended=0 AND next_retry_at<=?)
		ORDER BY created_at, id`, nowMs, nowMs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []OutboxItem{}
	for rows.Next() {
		item, err := scanOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ClaimOutbox moves queued/failed to sending atomically; false means
// someone else claimed it (or it is no longer sendable), so the caller
// must not send — this is the duplicate-send guard.
func (s *Store) ClaimOutbox(id int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE outbox SET state='sending', attempts=attempts+1,
		updated_at=? WHERE id=? AND state IN ('queued', 'failed')`,
		time.Now().UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// FinishOutbox records a processing outcome. Raw copies are retained
// only while they are still needed: raw_send goes once delivery is
// confirmed (state sent), raw_sent — the copy carrying Bcc — goes
// once the Sent APPEND lands. Neither lingers after success.
func (s *Store) FinishOutbox(id int64, state OutboxState, lastErr string,
	nextRetryAt int64, appended bool) error {
	_, err := s.db.Exec(`UPDATE outbox SET state=?, last_error=?,
		next_retry_at=?, sent_appended=?, updated_at=?,
		raw_send=CASE WHEN ?='sent' THEN '' ELSE raw_send END,
		raw_sent=CASE WHEN ? != 0 THEN '' ELSE raw_sent END
		WHERE id=?`,
		state, lastErr, nextRetryAt, boolToInt(appended),
		time.Now().UnixMilli(), state, boolToInt(appended), id)
	return err
}

// ClaimSentAppend claims the Sent APPEND for one sent item by pushing
// its next_retry_at out by the lease; concurrent processors lose and
// must not APPEND a second copy. The claim is due-gated, so a backed
// -off item is not claimed early. A crash mid-APPEND retries after
// the lease expires.
func (s *Store) ClaimSentAppend(id int64, nowMs, leaseMs int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE outbox SET next_retry_at=?, updated_at=?
		WHERE id=? AND state='sent' AND sent_appended=0 AND next_retry_at<=?`,
		nowMs+leaseMs, nowMs, id, nowMs)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// PurgeSentRaw clears raw copies from rows that are fully done
// (sent + appended), including rows finished by older builds.
func (s *Store) PurgeSentRaw() error {
	_, err := s.db.Exec(`UPDATE outbox SET raw_send='', raw_sent=''
		WHERE state='sent' AND sent_appended=1
		AND (length(raw_send) > 0 OR length(raw_sent) > 0)`)
	return err
}

// RetryOutbox requeues a failed/uncertain item for manual retry. The
// attempts counter resets so backoff starts fresh; for uncertain items
// the caller must have warned that a duplicate is possible.
func (s *Store) RetryOutbox(id int64) error {
	res, err := s.db.Exec(`UPDATE outbox SET state='queued', attempts=0,
		next_retry_at=0, updated_at=? WHERE id=? AND state IN ('failed', 'uncertain')`,
		time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteOutbox discards an item (not while sending).
func (s *Store) DeleteOutbox(id int64) error {
	res, err := s.db.Exec(`DELETE FROM outbox WHERE id=? AND state != 'sending'`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RecoverSending marks leftover sending rows uncertain at startup: the
// process died mid-DATA, delivery is unknown, auto-resend is forbidden.
func (s *Store) RecoverSending() (int64, error) {
	res, err := s.db.Exec(`UPDATE outbox SET state='uncertain',
		last_error='发送中断，投递结果不确定，请确认后再手动重试',
		next_retry_at=0, updated_at=? WHERE state='sending'`,
		time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// RequeueOutboxOffline records a connectivity failure without
// counting it as an attempt: ClaimOutbox already incremented the
// counter, so it is handed back. Being offline must not exhaust
// the automatic-retry budget and strand the message as failed.
func (s *Store) RequeueOutboxOffline(id int64, lastErr string, nextRetryAt int64) error {
	_, err := s.db.Exec(`UPDATE outbox SET state='failed',
		attempts=MAX(0, attempts-1), last_error=?, next_retry_at=?,
		updated_at=? WHERE id=?`,
		lastErr, nextRetryAt, time.Now().UnixMilli(), id)
	return err
}
