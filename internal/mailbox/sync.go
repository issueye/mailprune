package mailbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/store"
)

// SyncState is one account's honest sync status.
type SyncState string

const (
	SyncNever   SyncState = "never"
	SyncRunning SyncState = "syncing"
	SyncOK      SyncState = "ok"
	SyncFailed  SyncState = "failed"
)

// SyncStatus is the UI-facing status of one account.
type SyncStatus struct {
	State      SyncState
	LastSyncAt int64
	Err        string
	// NeedsReauth: OAuth refresh failed; UI offers re-authorization.
	NeedsReauth bool
}

// AccountView is an account plus the display facts the switcher needs:
// fixed color label, inbox unread, sync status.
type AccountView struct {
	Account store.Account
	Color   string
	Unread  int
	Status  SyncStatus
}

// accountColors rotate per account, in creation order: terracotta, pine,
// indigo, ochre — the design's fixed label palette.
var accountColors = []string{"#c0562f", "#3e7d5b", "#3f5f9e", "#b07d2b"}

// Accounts returns account views for the switcher.
func (s *Service) Accounts(ctx context.Context) ([]AccountView, error) {
	accounts, err := s.store.ListAccounts()
	if err != nil {
		return nil, err
	}
	unread, err := s.store.UnreadByAccount()
	if err != nil {
		return nil, err
	}
	out := make([]AccountView, 0, len(accounts))
	for i, account := range accounts {
		out = append(out, AccountView{
			Account: account,
			Color:   accountColors[i%len(accountColors)],
			Unread:  unread[account.ID],
			Status:  s.statusOf(account.ID),
		})
	}
	return out, nil
}

func (s *Service) statusOf(accountID int64) SyncStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if status, ok := s.statuses[accountID]; ok {
		return status
	}
	return SyncStatus{State: SyncNever}
}

func (s *Service) setStatus(accountID int64, status SyncStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statuses == nil {
		s.statuses = map[int64]SyncStatus{}
	}
	s.statuses[accountID] = status
}

// Folders returns the folder list for a view: accountID 0 is the unified
// view aggregated by special use.
func (s *Service) Folders(ctx context.Context, accountID int64) ([]store.Folder, error) {
	if accountID == 0 {
		return s.store.UnifiedFolders()
	}
	return s.store.ListFolders(accountID)
}

// Messages returns the message list for a view/folder, newest first.
func (s *Service) Messages(ctx context.Context, accountID, folderID int64, special mail.SpecialUse) ([]store.Message, error) {
	return s.store.ListMessages(accountID, folderID, special, 200)
}

// Message returns one message for the detail pane.
func (s *Service) Message(ctx context.Context, id int64) (store.Message, error) {
	return s.store.GetMessage(id)
}

// SyncAccount runs one incremental sync and reconciles the store. The
// status only reads ok after the store commit; failures stay visible.
func (s *Service) SyncAccount(ctx context.Context, accountID int64) error {
	if s.syncer == nil {
		return fmt.Errorf("同步引擎未配置")
	}
	account, err := s.store.GetAccount(accountID)
	if err != nil {
		return err
	}
	secret, err := s.credential(ctx, accountID)
	if err != nil {
		return err
	}
	// Replay queued local operations first, so the sync below
	// reconciles against a server that already has them. Failure
	// (offline) leaves ops queued; the sync will report honestly.
	_ = s.ProcessPendingOps(ctx, accountID)
	prev := s.statusOf(accountID)
	s.setStatus(accountID, SyncStatus{State: SyncRunning, LastSyncAt: prev.LastSyncAt})
	cursors, err := s.store.FolderCursors(accountID)
	if err != nil {
		s.setStatus(accountID, SyncStatus{State: SyncFailed, LastSyncAt: prev.LastSyncAt, Err: err.Error()})
		return err
	}
	candidates, _ := s.store.AccountAttachmentPaths(accountID)
	result, err := s.syncer.Sync(ctx, account.Settings, secret, cursors)
	if err != nil {
		s.setStatus(accountID, SyncStatus{State: SyncFailed, LastSyncAt: prev.LastSyncAt, Err: err.Error()})
		s.log.Warn("Sync failed", map[string]any{"email": account.Settings.Email, "error": err.Error()})
		return err
	}
	keep := map[string]bool{}
	for _, folderSync := range result.Folders {
		keep[folderSync.Folder.Name] = true
		folder, err := s.store.UpsertFolder(accountID, folderSync.Folder)
		if err != nil {
			s.setStatus(accountID, SyncStatus{State: SyncFailed, LastSyncAt: prev.LastSyncAt, Err: err.Error()})
			return err
		}
		if err := s.store.ApplyFolderSync(accountID, folder.ID, folderSync); err != nil {
			s.setStatus(accountID, SyncStatus{State: SyncFailed, LastSyncAt: prev.LastSyncAt, Err: err.Error()})
			return err
		}
	}
	// Folders the server no longer lists (deleted/renamed) leave the
	// local store too, ghosts and all. An empty LIST is treated as
	// untrustworthy rather than as "delete everything".
	if len(result.Folders) > 0 {
		if err := s.store.PruneFolders(accountID, keep); err != nil {
			s.setStatus(accountID, SyncStatus{State: SyncFailed, LastSyncAt: prev.LastSyncAt, Err: err.Error()})
			return err
		}
	}
	// Validity resets, vanished messages and pruned folders may have
	// orphaned downloaded attachment files.
	s.pruneAttachmentFiles(candidates)
	s.setStatus(accountID, SyncStatus{State: SyncOK, LastSyncAt: time.Now().UnixMilli()})
	s.notifyNewMail(account, cursors, result)
	s.log.Info("Sync ok", map[string]any{"email": account.Settings.Email, "folders": len(result.Folders)})
	// Progressive body fetch: envelope sync is already committed and
	// reported ok; bodies backfill newest-first within this round.
	s.backfillBodies(ctx, accountID)
	s.SyncDirtyDrafts(ctx, accountID)
	return nil
}

// SyncAll syncs every enabled account; one failure does not stop others.
func (s *Service) SyncAll(ctx context.Context) error {
	accounts, err := s.store.ListAccounts()
	if err != nil {
		return err
	}
	var firstErr error
	for _, account := range accounts {
		if !account.Enabled {
			continue
		}
		if err := s.SyncAccount(ctx, account.ID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Start launches the background engine: one worker per enabled account,
// IDLE-driven with polling fallback. Stop ends it. Safe to call once.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	if s.engineCtx != nil {
		s.mu.Unlock()
		return
	}
	engineCtx, cancel := context.WithCancel(ctx)
	s.engineCtx, s.engineCancel = engineCtx, cancel
	s.workers = map[int64]bool{}
	s.mu.Unlock()

	// A previous process may have died mid-DATA: those items are
	// uncertain, never auto-resent.
	_ = s.store.PurgeSentRaw()
	if n, err := s.store.RecoverSending(); err == nil && n > 0 {
		s.log.Warn("Recovered interrupted sends as uncertain",
			map[string]any{"count": n})
	}
	go s.outboxLoop(engineCtx)
	accounts, err := s.store.ListAccounts()
	if err != nil {
		s.log.Warn("Sync engine start", map[string]any{"error": err.Error()})
		return
	}
	for _, account := range accounts {
		if account.Enabled {
			s.ensureWorker(account.ID)
		}
	}
}

// Stop ends the background engine.
func (s *Service) Stop() {
	s.mu.Lock()
	cancel := s.engineCancel
	s.engineCtx, s.engineCancel = nil, nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Service) ensureWorker(accountID int64) {
	s.mu.Lock()
	if s.engineCtx == nil || s.workers[accountID] {
		s.mu.Unlock()
		return
	}
	s.workers[accountID] = true
	ctx := s.engineCtx
	s.mu.Unlock()
	go s.worker(ctx, accountID)
}

// worker syncs, then waits: IDLE change, poll interval, or shutdown.
// IDLE-unsupported and watch failures degrade to polling, never to a
// silently stale inbox.
func (s *Service) worker(ctx context.Context, accountID int64) {
	poll := s.PollInterval
	if poll <= 0 {
		poll = time.Minute
	}
	for {
		_ = s.SyncAccount(ctx, accountID)
		if ctx.Err() != nil {
			return
		}
		account, err := s.store.GetAccount(accountID)
		if err != nil {
			return // account deleted
		}
		secret, err := s.credential(ctx, accountID)
		if err != nil {
			return
		}
		watchCtx, cancel := context.WithTimeout(ctx, poll)
		err = s.syncer.Watch(watchCtx, account.Settings, secret, nil)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil && !errors.Is(err, provider.ErrIdleUnsupported) &&
			!errors.Is(err, context.DeadlineExceeded) {
			// Watch broke (network, auth): back off briefly, then the
			// loop resyncs and retries; status already shows failures.
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
	}
}
