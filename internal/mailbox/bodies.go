package mailbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/store"
)

// progressiveBodyBatch bounds how many bodies one backfill round
// fetches (over one connection when the adapter supports it),
// newest first; progressiveBodyRounds bounds one background launch.
// Opening a message fetches its body immediately regardless.
const (
	progressiveBodyBatch  = 50
	progressiveBodyRounds = 4
)

func (s *Service) fetcher() (provider.Fetcher, error) {
	fetcher, ok := s.syncer.(provider.Fetcher)
	if !ok || fetcher == nil {
		return nil, fmt.Errorf("正文拉取未配置")
	}
	return fetcher, nil
}

// EnsureBody returns the message with its body, fetching and storing it
// first when it has not landed yet. Already-fetched bodies are served
// from disk, so reading works offline.
func (s *Service) EnsureBody(ctx context.Context, messageID int64) (store.Message, error) {
	message, err := s.store.GetMessage(messageID)
	if err != nil {
		return store.Message{}, err
	}
	if message.Message.BodyFetched {
		return message, nil
	}
	if err := s.fetchBody(ctx, message.AccountID, store.BodyRef{
		MessageID: message.ID, FolderName: message.FolderName,
		UID: message.Message.UID,
	}); err != nil {
		return message, err
	}
	return s.store.GetMessage(messageID)
}

func (s *Service) fetchBody(ctx context.Context, accountID int64, ref store.BodyRef) error {
	fetcher, err := s.fetcher()
	if err != nil {
		return err
	}
	account, err := s.store.GetAccount(accountID)
	if err != nil {
		return err
	}
	secret, err := s.credential(ctx, accountID)
	if err != nil {
		return err
	}
	body, attachments, err := fetcher.FetchBody(ctx, account.Settings, secret,
		ref.FolderName, ref.UID)
	if err != nil && s.handleAuthFailure(ctx, accountID, err) {
		if fresh, credErr := s.credential(ctx, accountID); credErr == nil {
			body, attachments, err = fetcher.FetchBody(ctx, account.Settings, fresh,
				ref.FolderName, ref.UID)
		}
	}
	if err != nil {
		return err
	}
	candidates, _ := s.store.MessageAttachmentPaths(ref.MessageID)
	if err := s.store.SaveBody(ref.MessageID, body, attachments); err != nil {
		return err
	}
	// Attachment rows reconciled away by the refetch may orphan files.
	s.pruneAttachmentFiles(candidates)
	return nil
}

// startBackfill launches progressive body backfill in the
// background (one launch per account at a time), so neither IDLE
// nor a manual sync waits on body downloads.
func (s *Service) startBackfill(ctx context.Context, accountID int64) {
	s.mu.Lock()
	if s.backfillRunning == nil {
		s.backfillRunning = map[int64]bool{}
	}
	if s.backfillRunning[accountID] {
		s.mu.Unlock()
		return
	}
	s.backfillRunning[accountID] = true
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.backfillRunning, accountID)
			s.mu.Unlock()
		}()
		if s.backfillBodies(ctx, accountID) > 0 && s.OnBodiesBackfilled != nil {
			s.OnBodiesBackfilled(accountID)
		}
	}()
}

// backfillBodies progressively fetches missing bodies, newest
// first, reusing one connection per batch when the adapter
// supports it. Failures are logged, not fatal: the envelope sync
// already succeeded and the next round (or opening the mail)
// retries. Returns how many bodies landed.
func (s *Service) backfillBodies(ctx context.Context, accountID int64) int {
	landed := 0
	for round := 0; round < progressiveBodyRounds; round++ {
		if ctx.Err() != nil {
			return landed
		}
		refs, err := s.store.PendingBodies(accountID, progressiveBodyBatch)
		if err != nil {
			s.log.Warn("Pending bodies", map[string]any{"error": err.Error()})
			return landed
		}
		if len(refs) == 0 {
			return landed
		}
		n, err := s.backfillBatch(ctx, accountID, refs)
		landed += n
		if err != nil {
			s.log.Warn("Body backfill stopped", map[string]any{"error": err.Error()})
			return landed
		}
		if n == 0 {
			return landed
		}
	}
	return landed
}

func (s *Service) backfillBatch(ctx context.Context, accountID int64, refs []store.BodyRef) (int, error) {
	if batcher, ok := s.syncer.(provider.BatchFetcher); ok && batcher != nil {
		return s.backfillBatchConnected(ctx, accountID, refs, batcher)
	}
	landed := 0
	for _, ref := range refs {
		if ctx.Err() != nil {
			return landed, ctx.Err()
		}
		if err := s.fetchBody(ctx, accountID, ref); err != nil {
			s.log.Warn("Body fetch failed", map[string]any{
				"folder": ref.FolderName, "uid": ref.UID, "error": err.Error()})
			return landed, err // likely offline/auth: stop hammering
		}
		landed++
	}
	return landed, nil
}

// backfillBatchConnected fetches one batch over a single login.
func (s *Service) backfillBatchConnected(ctx context.Context, accountID int64,
	refs []store.BodyRef, batcher provider.BatchFetcher) (int, error) {
	account, err := s.store.GetAccount(accountID)
	if err != nil {
		return 0, err
	}
	secret, err := s.credential(ctx, accountID)
	if err != nil {
		return 0, err
	}
	requests := make([]provider.BodyRequest, len(refs))
	for i, ref := range refs {
		requests[i] = provider.BodyRequest{Folder: ref.FolderName, UID: ref.UID}
	}
	results, err := batcher.FetchBodies(ctx, account.Settings, secret, requests)
	if err != nil && s.handleAuthFailure(ctx, accountID, err) {
		if fresh, credErr := s.credential(ctx, accountID); credErr == nil {
			results, err = batcher.FetchBodies(ctx, account.Settings, fresh, requests)
		}
	}
	landed := 0
	for i, result := range results {
		if i >= len(refs) {
			break
		}
		if result.Err != nil {
			s.log.Warn("Body fetch failed", map[string]any{
				"folder": result.Folder, "uid": result.UID, "error": result.Err.Error()})
			continue
		}
		candidates, _ := s.store.MessageAttachmentPaths(refs[i].MessageID)
		if err := s.store.SaveBody(refs[i].MessageID, result.Body, result.Attachments); err != nil {
			return landed, err
		}
		s.pruneAttachmentFiles(candidates)
		landed++
	}
	return landed, err
}

// SetImagesAllowed records the per-message remote-image choice. The
// text view never loads remote images either way; the flag is the
// user's recorded consent for a future rendering surface.
func (s *Service) SetImagesAllowed(ctx context.Context, messageID int64, allowed bool) error {
	return s.store.SetImagesAllowed(messageID, allowed)
}

// DownloadAttachment fetches one attachment's bytes into the
// content-addressed store (attachments/<sha256-prefix>/<sha256>) and
// returns the updated row. Identical bytes deduplicate to one file.
func (s *Service) DownloadAttachment(ctx context.Context, attachmentID int64) (store.Attachment, error) {
	attachment, err := s.store.GetAttachment(attachmentID)
	if err != nil {
		return store.Attachment{}, err
	}
	if attachment.Downloaded() {
		if _, err := os.Stat(s.attachmentPath(attachment.StoragePath)); err == nil {
			return attachment, nil
		}
		// File vanished (user cleaned the data dir): refetch below.
	}
	message, err := s.store.GetMessageSummary(attachment.MessageID)
	if err != nil {
		return store.Attachment{}, err
	}
	if attachment.Meta.PartID == "" {
		// Legacy metadata without a part id: refetch the body first,
		// which replaces it with structured rows.
		if _, err := s.EnsureBody(ctx, attachment.MessageID); err != nil {
			return store.Attachment{}, err
		}
		fresh, err := s.store.Attachments(attachment.MessageID)
		if err != nil {
			return store.Attachment{}, err
		}
		found := false
		for _, candidate := range fresh {
			if candidate.Meta.Filename == attachment.Meta.Filename &&
				candidate.Meta.PartID != "" {
				attachment, found = candidate, true
				break
			}
		}
		if !found {
			return store.Attachment{}, fmt.Errorf("附件在服务器上不存在")
		}
	}
	fetcher, err := s.fetcher()
	if err != nil {
		return store.Attachment{}, err
	}
	account, err := s.store.GetAccount(message.AccountID)
	if err != nil {
		return store.Attachment{}, err
	}
	secret, err := s.credential(ctx, message.AccountID)
	if err != nil {
		return store.Attachment{}, err
	}
	// Stream decoded bytes to a temp file, hashing as they land:
	// the attachment is never held whole in memory, and a failed
	// or over-cap download leaves nothing behind.
	download := func(secret string) (string, string, int64, error) {
		return s.storeAttachmentStream(func(w io.Writer) (int64, error) {
			return fetcher.FetchAttachment(ctx, account.Settings, secret,
				message.FolderName, message.Message.UID,
				attachment.Meta.PartID, attachment.Meta.Encoding, w)
		})
	}
	relPath, digest, size, err := download(secret)
	if err != nil && s.handleAuthFailure(ctx, message.AccountID, err) {
		if fresh, credErr := s.credential(ctx, message.AccountID); credErr == nil {
			relPath, digest, size, err = download(fresh)
		}
	}
	if err != nil {
		return store.Attachment{}, err
	}
	if err := s.store.MarkAttachmentDownloaded(attachment.ID,
		digest, relPath, size); err != nil {
		return store.Attachment{}, err
	}
	return s.store.GetAttachment(attachment.ID)
}

func (s *Service) attachmentPath(relPath string) string {
	return filepath.Join(s.AttachmentsDir, filepath.FromSlash(relPath))
}

// storeAttachmentStream lands streamed bytes content-addressed
// (attachments/<sha256-prefix>/<sha256>), hashing while writing to a
// temp file in the same directory and renaming into place, so a
// crash or failure never leaves a partial file at the final path.
// Identical bytes deduplicate to the existing file.
func (s *Service) storeAttachmentStream(
	write func(w io.Writer) (int64, error)) (relPath, digest string, size int64, err error) {
	if s.AttachmentsDir == "" {
		return "", "", 0, fmt.Errorf("附件目录未配置")
	}
	if err := os.MkdirAll(s.AttachmentsDir, 0o700); err != nil {
		return "", "", 0, err
	}
	tmp, err := os.CreateTemp(s.AttachmentsDir, ".download-*")
	if err != nil {
		return "", "", 0, err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	hash := sha256.New()
	size, err = write(io.MultiWriter(tmp, hash))
	if err != nil {
		_ = tmp.Close()
		return "", "", 0, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", "", 0, err
	}
	digest = hex.EncodeToString(hash.Sum(nil))
	relPath = digest[:2] + "/" + digest
	absPath := s.attachmentPath(relPath)
	if _, err := os.Stat(absPath); err == nil {
		return relPath, digest, size, nil // already stored: dedup
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o700); err != nil {
		return "", "", 0, err
	}
	if err := os.Rename(tmpPath, absPath); err != nil {
		if _, statErr := os.Stat(absPath); statErr == nil {
			return relPath, digest, size, nil
		}
		return "", "", 0, err
	}
	return relPath, digest, size, nil
}

// maxPreviewBytes caps AttachmentBytes (image preview): a huge
// attachment must not be pulled into memory just to preview it.
const maxPreviewBytes = 32 << 20

// AttachmentBytes returns a downloaded attachment's bytes (image
// preview). It does not fetch; call DownloadAttachment first.
func (s *Service) AttachmentBytes(attachment store.Attachment) ([]byte, error) {
	if !attachment.Downloaded() {
		return nil, fmt.Errorf("附件尚未下载")
	}
	if attachment.Meta.Size > maxPreviewBytes {
		return nil, fmt.Errorf("附件过大（%d MB），不支持预览，请保存后查看",
			attachment.Meta.Size>>20)
	}
	file, err := os.Open(s.attachmentPath(attachment.StoragePath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(io.LimitReader(file, maxPreviewBytes+1))
}

// SaveAttachmentCopy copies a downloaded attachment into dir under a
// traversal-safe version of its filename, suffixing on collision,
// streaming so a large attachment never loads whole. Returns the
// written path.
func (s *Service) SaveAttachmentCopy(attachment store.Attachment, dir string) (string, error) {
	if !attachment.Downloaded() {
		return "", fmt.Errorf("附件尚未下载")
	}
	src, err := os.Open(s.attachmentPath(attachment.StoragePath))
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Close() }()
	name := SafeFilename(attachment.Meta.Filename)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	target := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			if _, err := io.Copy(file, src); err != nil {
				_ = file.Close()
				_ = os.Remove(target)
				return "", err
			}
			return target, file.Close()
		}
		if !os.IsExist(err) {
			return "", err
		}
		target = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
	}
}

// SafeFilename strips any directory components and hostile characters
// from a server-supplied filename.
func SafeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || strings.ContainsRune(`<>:"|?*`, r) {
			return '_'
		}
		return r
	}, name)
	name = strings.Trim(name, ". ")
	if name == "" {
		return "attachment"
	}
	return name
}

// Search runs a local full-text search. accountID 0 is every account.
func (s *Service) Search(ctx context.Context, query store.SearchQuery) ([]store.Message, error) {
	return s.store.Search(query)
}

// pruneAttachmentFiles deletes candidate content-addressed files that
// nothing references any more (another account's message or a draft
// may share the same bytes; those files stay).
func (s *Service) pruneAttachmentFiles(candidates []string) {
	if s.AttachmentsDir == "" {
		return
	}
	for _, relPath := range candidates {
		if relPath == "" {
			continue
		}
		referenced, err := s.store.AttachmentPathReferenced(relPath)
		if err != nil || referenced {
			continue
		}
		_ = os.Remove(s.attachmentPath(relPath))
	}
}
