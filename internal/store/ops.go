package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
)

// OpState is a queued operation's lifecycle: pending replays with
// backoff; conflict waits for a human (retry or dismiss).
type OpState string

const (
	OpPending  OpState = "pending"
	OpConflict OpState = "conflict"
)

// PendingOp is one queued local operation with its message snapshot.
type PendingOp struct {
	ID           int64
	AccountID    int64
	AccountEmail string
	// LocalMessageID is the local message row the op was queued
	// from (0 once that row is gone); MessageID is the header
	// Message-ID used for move idempotency.
	LocalMessageID int64
	Kind           mail.OpKind
	FolderID       int64
	FolderName     string
	UID            uint32
	UIDValidity    uint32
	TargetFolder   string
	TargetSpecial  mail.SpecialUse
	// MessageID/CopyDone make move replay idempotent (see
	// mail.RemoteOp).
	MessageID   string
	CopyDone    bool
	Subject     string
	FromAddr    string
	State       OpState
	Attempts    int
	LastError   string
	NextRetryAt int64
	CreatedAt   int64
	UpdatedAt   int64
}

// Remote converts the row to the protocol-neutral replay form.
func (op PendingOp) Remote() mail.RemoteOp {
	return mail.RemoteOp{
		Kind: op.Kind, Folder: op.FolderName, UID: op.UID,
		UIDValidity: op.UIDValidity, TargetFolder: op.TargetFolder,
		TargetSpecial: op.TargetSpecial, MessageID: op.MessageID,
		Attempts: op.Attempts, CopyDone: op.CopyDone,
	}
}

const pendingOpColumns = `p.id, p.account_id, a.email, p.message_id, p.op,
	p.folder_id, p.folder_name, p.uid, p.uid_validity, p.target_folder,
	p.target_special, p.message_id_hdr, p.copy_done, p.subject, p.from_addr,
	p.state, p.attempts, p.last_error, p.next_retry_at, p.created_at, p.updated_at`

func scanPendingOp(row interface{ Scan(...any) error }) (PendingOp, error) {
	var op PendingOp
	var copyDone int
	// MessageID (local row) is scanned into a throwaway-named field
	// first; the header Message-ID rides in op.MessageID below.
	var localMessageID int64
	err := row.Scan(&op.ID, &op.AccountID, &op.AccountEmail, &localMessageID,
		&op.Kind, &op.FolderID, &op.FolderName, &op.UID, &op.UIDValidity,
		&op.TargetFolder, &op.TargetSpecial, &op.MessageID, &copyDone,
		&op.Subject, &op.FromAddr,
		&op.State, &op.Attempts, &op.LastError, &op.NextRetryAt,
		&op.CreatedAt, &op.UpdatedAt)
	op.LocalMessageID = localMessageID
	op.CopyDone = copyDone != 0
	if errors.Is(err, sql.ErrNoRows) {
		return PendingOp{}, ErrNotFound
	}
	return op, err
}

// EnqueueOp queues one operation and applies it optimistically to the
// local message in the same transaction: flags flip in place,
// move/delete/archive/purge remove the local row (sync is barred from
// resurrecting it while the op is pending). A newer flag op supersedes
// a still-pending one for the same flag — local last write wins.
func (s *Store) EnqueueOp(op PendingOp) (PendingOp, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return PendingOp{}, err
	}
	defer func() { _ = tx.Rollback() }()

	switch op.Kind {
	case mail.OpMarkSeen, mail.OpMarkUnseen:
		if _, err := tx.Exec(`DELETE FROM pending_ops WHERE account_id=? AND
			folder_name=? AND uid=? AND state='pending' AND op IN ('mark_seen','mark_unseen')`,
			op.AccountID, op.FolderName, op.UID); err != nil {
			return PendingOp{}, err
		}
	case mail.OpFlag, mail.OpUnflag:
		if _, err := tx.Exec(`DELETE FROM pending_ops WHERE account_id=? AND
			folder_name=? AND uid=? AND state='pending' AND op IN ('flag','unflag')`,
			op.AccountID, op.FolderName, op.UID); err != nil {
			return PendingOp{}, err
		}
	}

	now := time.Now().UnixMilli()
	res, err := tx.Exec(`INSERT INTO pending_ops
		(account_id, message_id, op, folder_id, folder_name, uid, uid_validity,
		 target_folder, target_special, message_id_hdr, subject, from_addr,
		 state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
		op.AccountID, op.LocalMessageID, op.Kind, op.FolderID, op.FolderName,
		op.UID, op.UIDValidity, op.TargetFolder, op.TargetSpecial,
		op.MessageID, op.Subject, op.FromAddr, now, now)
	if err != nil {
		return PendingOp{}, fmt.Errorf("store: enqueue op: %w", err)
	}
	id, _ := res.LastInsertId()

	// Keep the server-count estimate in step with the optimistic
	// apply, so unread badges (which read server counts once
	// synced, including unsynced older mail) move immediately
	// instead of waiting for the next sync to overwrite them.
	var wasSeen int
	var msgFolderID int64
	if err := tx.QueryRow(`SELECT seen, folder_id FROM messages WHERE id=?`,
		op.LocalMessageID).Scan(&wasSeen, &msgFolderID); err == nil {
		adjust := func(folderID int64, dTotal, dUnread int) {
			_, _ = tx.Exec(`UPDATE folders SET
				server_total=MAX(0, server_total+?),
				server_unread=MAX(0, server_unread+?)
				WHERE id=? AND last_sync_at > 0`, dTotal, dUnread, folderID)
		}
		unseen := 0
		if wasSeen == 0 {
			unseen = 1
		}
		switch op.Kind {
		case mail.OpMarkSeen:
			adjust(msgFolderID, 0, -unseen)
		case mail.OpMarkUnseen:
			if wasSeen != 0 {
				adjust(msgFolderID, 0, 1)
			}
		case mail.OpFlag, mail.OpUnflag:
		default: // move / delete / archive / purge leaves the source
			adjust(msgFolderID, -1, -unseen)
			if op.Kind != mail.OpPurge {
				var targetID int64
				var err error
				if op.TargetFolder != "" {
					err = tx.QueryRow(`SELECT id FROM folders
						WHERE account_id=? AND name=?`,
						op.AccountID, op.TargetFolder).Scan(&targetID)
				} else if op.TargetSpecial != "" {
					err = tx.QueryRow(`SELECT id FROM folders
						WHERE account_id=? AND special=? ORDER BY id LIMIT 1`,
						op.AccountID, op.TargetSpecial).Scan(&targetID)
				}
				if err == nil && targetID != 0 && targetID != msgFolderID {
					adjust(targetID, 1, unseen)
				}
			}
		}
	}

	// Optimistic local apply, keyed by the local message row.
	switch op.Kind {
	case mail.OpMarkSeen, mail.OpMarkUnseen:
		_, err = tx.Exec(`UPDATE messages SET seen=? WHERE id=?`,
			boolToInt(op.Kind == mail.OpMarkSeen), op.LocalMessageID)
	case mail.OpFlag, mail.OpUnflag:
		_, err = tx.Exec(`UPDATE messages SET flagged=? WHERE id=?`,
			boolToInt(op.Kind == mail.OpFlag), op.LocalMessageID)
	default: // move / delete / archive / purge: the row leaves this folder now
		if _, err = tx.Exec(`DELETE FROM messages_fts WHERE rowid=?`, op.LocalMessageID); err == nil {
			_, err = tx.Exec(`DELETE FROM messages WHERE id=?`, op.LocalMessageID)
		}
	}
	if err != nil {
		return PendingOp{}, fmt.Errorf("store: optimistic apply %s: %w", op.Kind, err)
	}
	if err := tx.Commit(); err != nil {
		return PendingOp{}, err
	}
	return s.GetPendingOp(id)
}

// GetPendingOp returns one queued operation.
func (s *Store) GetPendingOp(id int64) (PendingOp, error) {
	return scanPendingOp(s.db.QueryRow(`SELECT `+pendingOpColumns+`
		FROM pending_ops p JOIN accounts a ON a.id=p.account_id WHERE p.id=?`, id))
}

// ListPendingOps returns queued operations oldest first; accountID 0
// spans every account (unified view).
func (s *Store) ListPendingOps(accountID int64) ([]PendingOp, error) {
	query := `SELECT ` + pendingOpColumns + `
		FROM pending_ops p JOIN accounts a ON a.id=p.account_id`
	var args []any
	if accountID != 0 {
		query += ` WHERE p.account_id=?`
		args = append(args, accountID)
	}
	query += ` ORDER BY p.id`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []PendingOp{}
	for rows.Next() {
		op, err := scanPendingOp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// DuePendingOps returns one account's replayable operations as a
// strict FIFO prefix: pending ops in queue order, stopping at the
// first one still in backoff. A later op therefore never overtakes
// an earlier backed-off one (mark-seen then move, delete then
// re-flag, … must land in the order the user did them). Conflicted
// ops are terminal until a human acts and do not block the queue
// behind them.
func (s *Store) DuePendingOps(accountID, nowMs int64) ([]PendingOp, error) {
	rows, err := s.db.Query(`SELECT `+pendingOpColumns+`
		FROM pending_ops p JOIN accounts a ON a.id=p.account_id
		WHERE p.account_id=? AND p.state='pending'
		ORDER BY p.id`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []PendingOp{}
	for rows.Next() {
		op, err := scanPendingOp(rows)
		if err != nil {
			return nil, err
		}
		if op.NextRetryAt > nowMs {
			break // head-of-line backoff blocks everything behind it
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// PendingOpCounts returns (pending, conflict) counts for badges.
func (s *Store) PendingOpCounts() (int, int, error) {
	var pending, conflict int
	err := s.db.QueryRow(`SELECT
		COALESCE(SUM(state='pending'), 0), COALESCE(SUM(state='conflict'), 0)
		FROM pending_ops`).Scan(&pending, &conflict)
	return pending, conflict, err
}

// FinishOp records a replay outcome. Applied ops are deleted by the
// caller via DeletePendingOp; this stamps failure/conflict state.
// countAttempt=false is for connectivity failures: the op backs off
// without burning one of its counted attempts, so being offline for
// hours never parks it as a conflict. copyDone is sticky: once a
// move's COPY is confirmed it stays recorded across retries.
func (s *Store) FinishOp(id int64, state OpState, lastErr string,
	nextRetryAt int64, countAttempt, copyDone bool) error {
	_, err := s.db.Exec(`UPDATE pending_ops SET state=?,
		attempts=attempts+?, copy_done=MAX(copy_done, ?),
		last_error=?, next_retry_at=?, updated_at=? WHERE id=?`,
		state, boolToInt(countAttempt), boolToInt(copyDone),
		lastErr, nextRetryAt, time.Now().UnixMilli(), id)
	return err
}

// RetryPendingOp requeues a conflicted (or backed-off) op for replay.
// copy_done is preserved: a manually retried move must still not
// duplicate a copy an earlier attempt already made.
func (s *Store) RetryPendingOp(id int64) error {
	res, err := s.db.Exec(`UPDATE pending_ops SET state='pending', attempts=0,
		next_retry_at=0, updated_at=? WHERE id=?`, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeletePendingOp removes an applied op, or dismisses a conflict the
// user accepted (the next sync then shows server truth again).
func (s *Store) DeletePendingOp(id int64) error {
	res, err := s.db.Exec(`DELETE FROM pending_ops WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// FolderBySpecial resolves one account's special folder, if synced.
func (s *Store) FolderBySpecial(accountID int64, special mail.SpecialUse) (Folder, error) {
	row := s.db.QueryRow(`SELECT `+folderColumns+` FROM folders f
		WHERE f.account_id=? AND f.special=? ORDER BY f.id LIMIT 1`, accountID, special)
	return scanFolder(row)
}

// FolderValidity returns a stored folder's UIDValidity (0 if unknown).
func (s *Store) FolderValidity(folderID int64) uint32 {
	var validity uint32
	_ = s.db.QueryRow(`SELECT uid_validity FROM folders WHERE id=?`, folderID).Scan(&validity)
	return validity
}
