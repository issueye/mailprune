package mailbox

import (
	"context"
	"fmt"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/store"
)

// maxOpAttempts caps automatic replay retries; past it the op parks
// as a conflict for a human instead of retrying forever.
const maxOpAttempts = 8

func (s *Service) operator() (provider.Operator, error) {
	if s.Operator != nil {
		return s.Operator, nil
	}
	operator, ok := s.syncer.(provider.Operator)
	if !ok || operator == nil {
		return nil, fmt.Errorf("离线回写未配置")
	}
	return operator, nil
}

// enqueue builds a queued op from a stored message and applies it
// locally at once. The replay kick is best-effort: offline, the op
// simply stays queued with its state visible.
func (s *Service) enqueue(ctx context.Context, msg store.Message,
	kind mail.OpKind, targetFolder string, targetSpecial mail.SpecialUse) error {
	_, err := s.store.EnqueueOp(store.PendingOp{
		AccountID: msg.AccountID, LocalMessageID: msg.ID, Kind: kind,
		FolderID: msg.FolderID, FolderName: msg.FolderName,
		UID: msg.Message.UID, UIDValidity: s.store.FolderValidity(msg.FolderID),
		TargetFolder: targetFolder, TargetSpecial: targetSpecial,
		MessageID: msg.Message.MessageID,
		Subject:   msg.Message.Subject, FromAddr: msg.Message.FromAddr,
	})
	if err != nil {
		return err
	}
	s.kickOps(msg.AccountID)
	return nil
}

// kickOps replays in the background when the engine is running.
func (s *Service) kickOps(accountID int64) {
	s.mu.Lock()
	ctx := s.engineCtx
	s.mu.Unlock()
	if ctx == nil {
		return
	}
	go func() { _ = s.ProcessPendingOps(ctx, accountID) }()
}

// applyToMessages loads each message and enqueues one op per message;
// one failure does not stop the rest (bulk actions).
func (s *Service) applyToMessages(ctx context.Context, ids []int64,
	kind mail.OpKind, targetFolder string, targetSpecial mail.SpecialUse) error {
	var firstErr error
	for _, id := range ids {
		msg, err := s.store.GetMessageSummary(id)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if kind == mail.OpMove && targetFolder == msg.FolderName {
			continue // already there; queueing would hide it until sync
		}
		// Delete inside the trash is a permanent expunge.
		opKind := kind
		if kind == mail.OpDelete && msg.FolderSpecial == mail.SpecialTrash {
			opKind = mail.OpPurge
		}
		if err := s.enqueue(ctx, msg, opKind, targetFolder, targetSpecial); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// MarkSeen marks messages read/unread locally now, server on replay.
func (s *Service) MarkSeen(ctx context.Context, ids []int64, seen bool) error {
	kind := mail.OpMarkUnseen
	if seen {
		kind = mail.OpMarkSeen
	}
	return s.applyToMessages(ctx, ids, kind, "", mail.SpecialNone)
}

// SetFlagged stars/unstars messages.
func (s *Service) SetFlagged(ctx context.Context, ids []int64, flagged bool) error {
	kind := mail.OpUnflag
	if flagged {
		kind = mail.OpFlag
	}
	return s.applyToMessages(ctx, ids, kind, "", mail.SpecialNone)
}

// MoveMessages moves messages to a folder of the same account, by
// server folder name. Cross-account moves are refused: IMAP has no
// such thing, and pretending otherwise would lose mail.
func (s *Service) MoveMessages(ctx context.Context, ids []int64, targetFolder string) error {
	if targetFolder == "" {
		return fmt.Errorf("请选择目标文件夹")
	}
	return s.applyToMessages(ctx, ids, mail.OpMove, targetFolder, mail.SpecialNone)
}

// DeleteMessages moves messages to the trash (permanent expunge when
// already there). The trash name resolves from the synced folder
// list now, or by special use at replay if not yet known.
func (s *Service) DeleteMessages(ctx context.Context, ids []int64) error {
	return s.applySpecial(ctx, ids, mail.OpDelete, mail.SpecialTrash)
}

// ArchiveMessages moves messages to the archive folder.
func (s *Service) ArchiveMessages(ctx context.Context, ids []int64) error {
	return s.applySpecial(ctx, ids, mail.OpArchive, mail.SpecialArchive)
}

func (s *Service) applySpecial(ctx context.Context, ids []int64,
	kind mail.OpKind, special mail.SpecialUse) error {
	var firstErr error
	for _, id := range ids {
		msg, err := s.store.GetMessageSummary(id)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if msg.FolderSpecial == special && kind != mail.OpDelete {
			continue // already archived
		}
		target := ""
		if folder, err := s.store.FolderBySpecial(msg.AccountID, special); err == nil {
			target = folder.Folder.Name
		}
		opKind := kind
		if kind == mail.OpDelete && msg.FolderSpecial == mail.SpecialTrash {
			opKind = mail.OpPurge
			target = ""
		}
		if err := s.enqueue(ctx, msg, opKind, target, special); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// PendingOps lists queued operations for the pending view;
// accountID 0 spans accounts.
func (s *Service) PendingOps(ctx context.Context, accountID int64) ([]store.PendingOp, error) {
	return s.store.ListPendingOps(accountID)
}

// PendingOpCounts returns (pending, conflict) for the rail badge.
func (s *Service) PendingOpCounts() (int, int) {
	pending, conflict, err := s.store.PendingOpCounts()
	if err != nil {
		return 0, 0
	}
	return pending, conflict
}

// RetryPendingOp requeues a conflicted op and kicks replay.
func (s *Service) RetryPendingOp(ctx context.Context, id int64) error {
	op, err := s.store.GetPendingOp(id)
	if err != nil {
		return err
	}
	if err := s.store.RetryPendingOp(id); err != nil {
		return err
	}
	s.kickOps(op.AccountID)
	return nil
}

// DismissPendingOp drops a conflict the user accepted; the next sync
// shows server truth again.
func (s *Service) DismissPendingOp(ctx context.Context, id int64) error {
	return s.store.DeletePendingOp(id)
}

// ProcessPendingOps replays one account's due operations in strict
// FIFO order. Replay serializes per account (kick vs worker vs
// manual) without blocking other accounts. A transient failure
// stops the round — later ops stay queued untouched behind it — and
// a connectivity failure backs off without counting as an attempt,
// so a long offline stretch never parks the queue as conflicts.
func (s *Service) ProcessPendingOps(ctx context.Context, accountID int64) error {
	unlock := s.opsLocks.lock(accountID)
	defer unlock()
	operator, err := s.operator()
	if err != nil {
		return nil
	}
	ops, err := s.store.DuePendingOps(accountID, time.Now().UnixMilli())
	if err != nil || len(ops) == 0 {
		return err
	}
	defer s.notifyStateChanged(accountID)
	account, err := s.store.GetAccount(accountID)
	if err != nil {
		return err
	}
	secret, err := s.credential(ctx, accountID)
	if err != nil {
		// Credential failures (offline token refresh, decrypt
		// mismatch) burn no attempts; the ops stay due for the
		// next kick once the credential works again.
		return err
	}
	remote := make([]mail.RemoteOp, len(ops))
	for i, op := range ops {
		remote[i] = op.Remote()
	}
	outcomes, err := operator.ApplyOps(ctx, account.Settings, secret, remote)
	if err != nil && s.handleAuthFailure(ctx, accountID, err) {
		// Revoked access token: refreshed above; the dial failed
		// before any op applied, so one retry is safe.
		if fresh, credErr := s.credential(ctx, accountID); credErr == nil {
			outcomes, err = operator.ApplyOps(ctx, account.Settings, fresh, remote)
		}
	}
	if err != nil {
		// The connection itself failed before anything was
		// decided. Connectivity failures back the head op off
		// without counting an attempt (offline ≠ failing);
		// anything else (auth refusal) counts toward the cap.
		// Only the head op is stamped — the rest keep their
		// state behind it, preserving FIFO.
		s.finishOpFailure(ops[0], err.Error(), provider.IsConnectionError(err), false)
		s.log.Warn("Pending ops replay failed",
			map[string]any{"email": account.Settings.Email, "error": err.Error()})
		return err
	}
	for i, op := range ops {
		if i >= len(outcomes) {
			break // not attempted; leave queued behind the head
		}
		outcome := outcomes[i]
		switch outcome.Status {
		case mail.OpApplied:
			_ = s.store.DeletePendingOp(op.ID)
		case mail.OpDeferred:
			// Not attempted (earlier op failed): untouched.
		case mail.OpConflict:
			_ = s.store.FinishOp(op.ID, store.OpConflict, outcome.Err, 0, true, outcome.Copied)
			s.log.Warn("Pending op conflict", map[string]any{
				"email": account.Settings.Email, "op": string(op.Kind),
				"error": outcome.Err})
		default:
			s.finishOpFailure(op, outcome.Err, outcome.Connection, outcome.Copied)
		}
	}
	return nil
}

// connRetryDelay is the flat backoff after a connectivity failure:
// short enough to recover promptly when the network returns, and
// not attempt-counted, so it can repeat indefinitely offline.
const connRetryDelay = 30 * time.Second

// finishOpFailure backs an op off, parking it as a conflict once the
// counted-attempt cap is hit so nothing retries forever invisibly.
// Connectivity failures never count and never park.
func (s *Service) finishOpFailure(op store.PendingOp, errText string, connection, copied bool) {
	if connection {
		next := time.Now().Add(connRetryDelay).UnixMilli()
		_ = s.store.FinishOp(op.ID, store.OpPending, errText, next, false, copied)
		return
	}
	if op.Attempts+1 >= maxOpAttempts {
		_ = s.store.FinishOp(op.ID, store.OpConflict,
			fmt.Sprintf("多次回放失败（%d 次）：%s", op.Attempts+1, errText), 0, true, copied)
		return
	}
	next := time.Now().Add(backoff(op.Attempts)).UnixMilli()
	_ = s.store.FinishOp(op.ID, store.OpPending, errText, next, true, copied)
}
