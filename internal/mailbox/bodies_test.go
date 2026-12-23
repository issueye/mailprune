package mailbox

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/secretbox"
	"github.com/learningdog1/mailprune/internal/store"
)

// fakeFetcherSyncer syncs envelopes, then serves bodies/parts on demand.
type fakeFetcherSyncer struct {
	fakeSyncer
	bodyCalls atomic.Int32 // backfill goroutine writes, test reads
}

func (f *fakeFetcherSyncer) FetchBody(ctx context.Context, s mail.Settings,
	secret, folder string, uid uint32) (mail.BodyContent, []mail.Attachment, error) {
	f.bodyCalls.Add(1)
	return mail.BodyContent{Text: "正文内容 fetched on demand"}, nil, nil
}

func (f *fakeFetcherSyncer) FetchAttachment(ctx context.Context, s mail.Settings,
	secret, folder string, uid uint32, partID, encoding string, w io.Writer) (int64, error) {
	n, err := w.Write([]byte("PDF-BYTES"))
	return int64(n), err
}

// TestProgressiveBodyAndAttachmentDownload: sync backfills bodies,
// EnsureBody is offline after that, attachment download is content
// addressed and deduplicates, save copy is traversal-safe.
func TestProgressiveBodyAndAttachmentDownload(t *testing.T) {
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	account, err := st.CreateAccount(mail.Settings{
		Email: "user@example.com", ProviderKind: "manual",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthPassword,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	attachment := mail.Attachment{PartID: "2", Filename: "../../evil.pdf",
		MimeType: "application/pdf", Size: 9, Encoding: "base64"}
	syncer := &fakeFetcherSyncer{fakeSyncer: fakeSyncer{results: []mail.SyncResult{
		inboxSync([]mail.FlagState{{UID: 1}, {UID: 2}},
			mail.Message{UID: 1, Subject: "One", DateUnixMilli: 1000,
				HasAttachments: true, Attachments: []mail.Attachment{attachment}},
			mail.Message{UID: 2, Subject: "Two", DateUnixMilli: 2000,
				HasAttachments: true, Attachments: []mail.Attachment{attachment}},
		),
	}}}
	svc := New(st, &fakeTester{}, syncer, logging.Discard())
	svc.AttachmentsDir = t.TempDir()
	ctx := context.Background()

	if err := svc.SyncAccount(ctx, account.ID); err != nil {
		t.Fatalf("SyncAccount: %v", err)
	}
	// Backfill runs in the background now; wait for it to land.
	deadline := time.Now().Add(5 * time.Second)
	for syncer.bodyCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if syncer.bodyCalls.Load() != 2 {
		t.Fatalf("progressive body fetches = %d, want 2", syncer.bodyCalls.Load())
	}
	messages, err := svc.Messages(ctx, 0, 0, mail.SpecialInbox)
	if err != nil || len(messages) != 2 || !messages[0].Message.BodyFetched {
		t.Fatalf("messages = %+v, %v", messages, err)
	}
	// Offline read: EnsureBody serves from disk without another fetch.
	detail, err := svc.EnsureBody(ctx, messages[0].ID)
	if err != nil || !strings.Contains(detail.Message.BodyText, "fetched on demand") {
		t.Fatalf("detail = %+v, %v", detail, err)
	}
	if syncer.bodyCalls.Load() != 2 {
		t.Fatalf("EnsureBody refetched: calls = %d", syncer.bodyCalls.Load())
	}
	// Search finds the fetched body.
	hits, err := svc.Search(ctx, store.SearchQuery{Text: "正文内容"})
	if err != nil || len(hits) != 2 {
		t.Fatalf("search hits = %+v, %v", hits, err)
	}

	// Download both copies of the same bytes: one content-addressed file.
	var paths []string
	for _, m := range messages {
		full, err := svc.Message(ctx, m.ID)
		if err != nil || len(full.Attachments) != 1 {
			t.Fatalf("attachments = %+v, %v", full.Attachments, err)
		}
		downloaded, err := svc.DownloadAttachment(ctx, full.Attachments[0].ID)
		if err != nil || !downloaded.Downloaded() || downloaded.SHA256 == "" {
			t.Fatalf("downloaded = %+v, %v", downloaded, err)
		}
		paths = append(paths, downloaded.StoragePath)
	}
	if paths[0] != paths[1] {
		t.Fatalf("dedup paths differ: %v", paths)
	}
	files := 0
	_ = filepath.Walk(svc.AttachmentsDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			files++
		}
		return nil
	})
	if files != 1 {
		t.Fatalf("stored files = %d, want 1 (dedup)", files)
	}

	// Save copy: traversal stripped, collision suffixed.
	full, _ := svc.Message(ctx, messages[0].ID)
	dir := t.TempDir()
	saved, err := svc.SaveAttachmentCopy(full.Attachments[0], dir)
	if err != nil || filepath.Base(saved) != "evil.pdf" {
		t.Fatalf("saved = %q, %v", saved, err)
	}
	saved2, err := svc.SaveAttachmentCopy(full.Attachments[0], dir)
	if err != nil || filepath.Base(saved2) != "evil (1).pdf" {
		t.Fatalf("saved2 = %q, %v", saved2, err)
	}
	if got := SafeFilename(`..\..\a/b:c*.txt`); got != "b_c_.txt" {
		t.Fatalf("SafeFilename = %q", got)
	}
}
