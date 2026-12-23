package mailbox

import (
	"context"
	"errors"
	"fmt"
	"sync"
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
	// NeedsReauth: OAuth refresh token is dead; UI offers
	// re-authorization. Transient refresh failures do not set it.
	NeedsReauth bool
	// Partial: the last round committed what it could but more
	// envelopes remain (huge mailbox / older backfill); the worker
	// continues immediately instead of waiting for IDLE/poll.
	Partial bool
	// UnsyncedOlder is how many older messages are not stored yet,
	// across folders, after the last round.
	UnsyncedOlder int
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

// MessagesPage returns one page of the message list, for load-more
// pagination past the first 200.
func (s *Service) MessagesPage(ctx context.Context, accountID, folderID int64, special mail.SpecialUse, limit, offset int) ([]store.Message, error) {
	return s.store.ListMessagesPage(accountID, folderID, special, limit, offset)
}

// Message returns one message for the detail pane.
func (s *Service) Message(ctx context.Context, id int64) (store.Message, error) {
	return s.store.GetMessage(id)
}

// SyncAccount runs one incremental sync round and reconciles the
// store folder by folder as results land: a folder that completes
// is committed even if a later folder (or the budget) fails the
// round. The status only reads ok after commits; partial rounds
// (more envelopes remain) say so and the worker continues at once.
func (s *Service) SyncAccount(ctx context.Context, accountID int64) error {
	// Per-account mutex: worker, manual sync and re-auth kicks for
	// the same account serialize instead of interleaving folder
	// commits, overwriting each other's status, or notifying the
	// same new mail twice. Other accounts sync in parallel.
	unlock := s.syncLocks.lock(accountID)
	defer func() {
		unlock()
		s.notifyStateChanged(accountID)
	}()
	if s.syncer == nil {
		return fmt.Errorf("同步引擎未配置")
	}
	account, err := s.store.GetAccount(accountID)
	if err != nil {
		return err
	}
	prevStatus := s.statusOf(accountID)
	secret, err := s.credential(ctx, accountID)
	if err != nil {
		// credential() stamps the status itself for OAuth failures
		// (NeedsReauth vs transient); only fill in when it did not.
		if status := s.statusOf(accountID); status == prevStatus {
			s.setStatus(accountID, SyncStatus{
				State: SyncFailed, LastSyncAt: prevStatus.LastSyncAt, Err: err.Error()})
		}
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

	// commit applies one folder outcome as it streams in.
	var committed []mail.FolderSync
	keep := map[string]bool{}
	unsyncedByFolder := map[string]int{}
	commit := func(folderSync mail.FolderSync) error {
		folder, err := s.store.UpsertFolder(accountID, folderSync.Folder)
		if err != nil {
			return err
		}
		if err := s.store.ApplyFolderSync(accountID, folder.ID, folderSync); err != nil {
			return err
		}
		committed = append(committed, folderSync)
		unsyncedByFolder[folderSync.Folder.Name] = folderSync.UnsyncedOlder
		return nil
	}

	run := func(secret string) (mail.SyncResult, error) {
		if streaming, ok := s.syncer.(provider.StreamingSyncer); ok {
			return streaming.SyncStreaming(ctx, account.Settings, secret, cursors, commit)
		}
		result, err := s.syncer.Sync(ctx, account.Settings, secret, cursors)
		for _, folderSync := range result.Folders {
			if commitErr := commit(folderSync); commitErr != nil && err == nil {
				err = commitErr
			}
		}
		if len(result.Listed) == 0 {
			for _, folderSync := range result.Folders {
				result.Listed = append(result.Listed, folderSync.Folder)
			}
		}
		return result, err
	}
	result, err := run(secret)
	if err != nil && s.handleAuthFailure(ctx, accountID, err) {
		// Access token revoked server-side: refreshed above, retry
		// the round once with the fresh token. Committed folders
		// re-commit idempotently.
		if fresh, credErr := s.credential(ctx, accountID); credErr == nil {
			committed = nil
			result, err = run(fresh)
		}
	}
	// Prune folders the server no longer lists (deleted/renamed, or
	// virtual system views now excluded) — only on a complete LIST,
	// which Listed proves even when a folder sync failed. An empty
	// LIST is untrustworthy, never "delete everything".
	if len(result.Listed) > 0 {
		for _, folder := range result.Listed {
			if folder.Selectable && !folder.Excluded {
				keep[folder.Name] = true
			}
		}
		if len(keep) > 0 {
			if pruneErr := s.store.PruneFolders(accountID, keep); pruneErr != nil && err == nil {
				err = pruneErr
			}
		}
	}
	// Validity resets, vanished messages and pruned folders may have
	// orphaned downloaded attachment files.
	s.pruneAttachmentFiles(candidates)
	if err != nil {
		s.setStatus(accountID, SyncStatus{State: SyncFailed, LastSyncAt: prev.LastSyncAt, Err: err.Error()})
		s.log.Warn("Sync failed", map[string]any{"email": account.Settings.Email, "error": err.Error()})
		return err
	}
	unsyncedOlder := 0
	for _, n := range unsyncedByFolder {
		unsyncedOlder += n
	}
	s.setStatus(accountID, SyncStatus{
		State: SyncOK, LastSyncAt: time.Now().UnixMilli(),
		Partial: result.Partial, UnsyncedOlder: unsyncedOlder,
	})
	s.notifyNewMail(account, cursors, mail.SyncResult{Folders: committed})
	s.log.Info("Sync ok", map[string]any{"email": account.Settings.Email,
		"folders": len(keep), "partial": result.Partial, "unsyncedOlder": unsyncedOlder})
	// Progressive body fetch in the background: envelope sync is
	// already committed and reported; bodies must not hold up IDLE
	// or a manual sync.
	s.startBackfill(ctx, accountID)
	s.SyncDirtyDrafts(ctx, accountID)
	return nil
}

// SyncAll syncs every enabled account in parallel (per-account
// locks keep same-account rounds serialized); one failure does not
// stop or delay the others.
func (s *Service) SyncAll(ctx context.Context) error {
	accounts, err := s.store.ListAccounts()
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for _, account := range accounts {
		if !account.Enabled {
			continue
		}
		wg.Add(1)
		go func(accountID int64) {
			defer wg.Done()
			if err := s.SyncAccount(ctx, accountID); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}(account.ID)
	}
	wg.Wait()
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
	if s.workers == nil {
		s.workers = map[int64]*workerState{}
	}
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

// ensureWorker starts the account's background worker if the engine
// is running, the account is enabled, and none is running yet.
func (s *Service) ensureWorker(accountID int64) {
	s.mu.Lock()
	engineCtx := s.engineCtx
	if engineCtx == nil || s.workers[accountID] != nil {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	if account, err := s.store.GetAccount(accountID); err != nil || !account.Enabled {
		return
	}
	s.mu.Lock()
	if s.engineCtx == nil || s.workers[accountID] != nil {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(s.engineCtx)
	state := &workerState{cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{})}
	if s.workers == nil {
		s.workers = map[int64]*workerState{}
	}
	s.workers[accountID] = state
	s.mu.Unlock()
	go s.worker(ctx, accountID, state)
}

// stopWorker cancels the account's worker (disable/delete): an
// in-flight sync round is interrupted via its context, and the
// worker mark is cleared so a later enable starts a fresh one.
func (s *Service) stopWorker(accountID int64) {
	s.mu.Lock()
	state := s.workers[accountID]
	delete(s.workers, accountID)
	s.mu.Unlock()
	if state != nil {
		state.cancel()
	}
}

// kickWorker wakes a worker sitting in backoff/poll wait (e.g. after
// re-authorization) so it syncs now instead of at the next retry.
func (s *Service) kickWorker(accountID int64) {
	s.mu.Lock()
	state := s.workers[accountID]
	s.mu.Unlock()
	if state != nil {
		select {
		case state.wake <- struct{}{}:
		default:
		}
	}
}

// waitWorker sleeps for d, returning false when the worker should
// exit (context cancelled) and true on wake/timeout.
func waitWorker(ctx context.Context, state *workerState, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-state.wake:
		return true
	case <-timer.C:
		return true
	}
}

// worker syncs, then waits: IDLE change, poll interval, partial-round
// continuation, or shutdown. Failures — credential failures included
// — back off and retry in the same worker; the worker never exits
// on a sync error, so re-authorization (which kicks it) or a network
// recovery resumes background sync without an app restart. IDLE
// unsupported degrades to interval polling, never a busy loop.
func (s *Service) worker(ctx context.Context, accountID int64, state *workerState) {
	defer func() {
		s.mu.Lock()
		if s.workers[accountID] == state {
			delete(s.workers, accountID)
		}
		s.mu.Unlock()
		close(state.done)
	}()
	poll := s.PollInterval
	if poll <= 0 {
		poll = time.Minute
	}
	backoff := s.WorkerBackoff
	if backoff <= 0 {
		backoff = 15 * time.Second
	}
	failures := 0
	for {
		if ctx.Err() != nil {
			return
		}
		account, err := s.store.GetAccount(accountID)
		if err != nil || !account.Enabled {
			return // deleted or disabled
		}
		err = s.SyncAccount(ctx, accountID)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failures++
			wait := backoff << min(failures-1, 4)
			if wait > 5*time.Minute {
				wait = 5 * time.Minute
			}
			if !waitWorker(ctx, state, wait) {
				return
			}
			continue
		}
		failures = 0
		if s.statusOf(accountID).Partial {
			// More envelopes remain: continue progressively after a
			// breath, instead of parking in IDLE for a poll cycle.
			if !waitWorker(ctx, state, 200*time.Millisecond) {
				return
			}
			continue
		}
		account, err = s.store.GetAccount(accountID)
		if err != nil || !account.Enabled {
			return
		}
		secret, err := s.credential(ctx, accountID)
		if err != nil {
			// Credential died between sync and watch: back off and
			// let the loop retry (re-auth kicks us awake).
			failures++
			if !waitWorker(ctx, state, backoff) {
				return
			}
			continue
		}
		watchCtx, cancel := context.WithTimeout(ctx, poll)
		err = s.syncer.Watch(watchCtx, account.Settings, secret, nil)
		cancel()
		if ctx.Err() != nil {
			return
		}
		switch {
		case err == nil:
			// IDLE reported a change: resync now.
		case errors.Is(err, provider.ErrIdleUnsupported):
			// Poll instead: wait a full interval before resyncing.
			// Returning immediately here would busy-loop logins.
			if !waitWorker(ctx, state, poll) {
				return
			}
		case errors.Is(err, context.DeadlineExceeded):
			// Quiet poll interval elapsed: resync.
		default:
			// Watch broke (network, revoked token): refresh the
			// credential if that was it, back off briefly, resync.
			s.handleAuthFailure(ctx, accountID, err)
			if !waitWorker(ctx, state, 5*time.Second) {
				return
			}
		}
	}
}
