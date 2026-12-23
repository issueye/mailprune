package store

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/secretbox"
)

// TestMigrateV6ToV7DataSafety: upgrading a P5 database invalidates
// stored bodies for refetch (text kept), dedupes attachment rows per
// part keeping the downloaded one, drops orphaned FTS rows and clears
// raw copies from sent+appended outbox rows.
func TestMigrateV6ToV7DataSafety(t *testing.T) {
	path := t.TempDir() + "/mailprune.db"
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for v := 0; v < 6; v++ {
		for _, stmt := range strings.Split(migrations[v], ";\n") {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("seed v%d: %v", v+1, err)
			}
		}
	}
	stmts := []string{
		`PRAGMA user_version = 6`,
		`INSERT INTO accounts (id, email, imap_host, imap_port, smtp_host,
			smtp_port, secret_encrypted, created_at, updated_at)
			VALUES (1, 'user@example.com', 'imap.example.com', 993,
			'smtp.example.com', 465, 'x', 0, 0)`,
		`INSERT INTO folders (id, account_id, name, special, uid_validity)
			VALUES (1, 1, 'INBOX', 'inbox', 1001)`,
		`INSERT INTO messages (id, account_id, folder_id, uid, subject,
			from_addr, date_ms, has_attachments)
			VALUES (1, 1, 1, 1, '旧主题', 'a@example.com', 1000, 1)`,
		// Mojibake body fetched by the old parser.
		`INSERT INTO message_bodies (message_id, text_plain, fetched_at)
			VALUES (1, 'ÂÒÂëÕýÎÄ', 12345)`,
		`INSERT INTO messages_fts (rowid, subject, from_name, from_addr, body)
			VALUES (1, '旧主题', '', 'a@example.com', 'ÂÒÂëÕýÎÄ')`,
		// Orphaned FTS row from a past account deletion.
		`INSERT INTO messages_fts (rowid, subject, from_name, from_addr, body)
			VALUES (999, '幽灵主题', '', 'ghost@example.com', '幽灵正文')`,
		// Duplicate attachment rows for one part, one downloaded.
		`INSERT INTO attachments (message_id, part_id, filename, mime_type)
			VALUES (1, '2', '=?GBK?B?xOO6?=.pdf', 'application/pdf')`,
		`INSERT INTO attachments (message_id, part_id, filename, mime_type,
			sha256, storage_path, downloaded_at)
			VALUES (1, '2', '报告.pdf', 'application/pdf', 'abc', 'ab/abc', 999)`,
		`INSERT INTO outbox (account_id, subject, raw_send, raw_sent, state,
			sent_appended, created_at, updated_at)
			VALUES (1, 'done', 'raw-send', 'raw-sent-with-bcc', 'sent', 1, 0, 0)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed v6: %v\n%s", err, stmt)
		}
	}
	_ = db.Close()

	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := Open(path, box)
	if err != nil {
		t.Fatalf("Open v6 db: %v", err)
	}
	t.Cleanup(st.Close)
	if version, _ := st.SchemaVersion(); version != 10 {
		t.Fatalf("version = %d, want 10", version)
	}
	// Body kept for reading but marked unfetched: refetch pending.
	message, err := st.GetMessage(1)
	if err != nil || message.Message.BodyFetched ||
		message.Message.BodyText != "ÂÒÂëÕýÎÄ" {
		t.Fatalf("migrated body = %+v, %v", message.Message, err)
	}
	pending, err := st.PendingBodies(1, 10)
	if err != nil || len(pending) != 1 || pending[0].MessageID != 1 {
		t.Fatalf("pending after migration = %+v, %v", pending, err)
	}
	// One attachment row, the downloaded one.
	if len(message.Attachments) != 1 ||
		message.Attachments[0].StoragePath != "ab/abc" ||
		message.Attachments[0].Meta.Filename != "报告.pdf" {
		t.Fatalf("attachments after migration = %+v", message.Attachments)
	}
	// Orphan FTS row gone; the real one stays.
	hits, err := st.Search(SearchQuery{Text: "幽灵正文"})
	if err != nil || len(hits) != 0 {
		t.Fatalf("orphan fts hits = %+v, %v", hits, err)
	}
	var orphans int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM messages_fts
		WHERE rowid NOT IN (SELECT id FROM messages)`).Scan(&orphans); err != nil ||
		orphans != 0 {
		t.Fatalf("orphan fts rows = %d, %v", orphans, err)
	}
	// Sent+appended raw copies cleared.
	var rawSend, rawSent string
	if err := st.db.QueryRow(`SELECT raw_send, raw_sent FROM outbox WHERE id=1`).
		Scan(&rawSend, &rawSent); err != nil || rawSend != "" || rawSent != "" {
		t.Fatalf("outbox raw = %q/%q, %v; want cleared", rawSend, rawSent, err)
	}
}

// TestSaveBodyReconcilesAttachments: a refetch replaces the attachment
// set exactly (stale leaf-numbered rows go), adopting downloaded bytes
// for a renumbered part; an empty set clears rows and the flag.
func TestSaveBodyReconcilesAttachments(t *testing.T) {
	st, account, folder := seedStore(t)
	err := st.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: 2,
		Present: []mail.FlagState{{UID: 1}},
		New: []mail.Message{{UID: 1, Subject: "x", DateUnixMilli: 1000,
			HasAttachments: true,
			Attachments: []mail.Attachment{{PartID: "5", Filename: "a.pdf",
				MimeType: "application/pdf", Encoding: "base64"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, _ := st.PendingBodies(account.ID, 10)
	messageID := pending[0].MessageID
	atts, _ := st.Attachments(messageID)
	if len(atts) != 1 {
		t.Fatalf("seeded attachments = %+v", atts)
	}
	if err := st.MarkAttachmentDownloaded(atts[0].ID, "deadbeef",
		"de/deadbeef", 4); err != nil {
		t.Fatal(err)
	}
	// Refetch: the part is really 1.2, not leaf 5.
	if err := st.SaveBody(messageID, mail.BodyContent{Text: "正文"},
		[]mail.Attachment{{PartID: "1.2", Filename: "a.pdf",
			MimeType: "application/pdf", Encoding: "base64"}}); err != nil {
		t.Fatal(err)
	}
	atts, _ = st.Attachments(messageID)
	if len(atts) != 1 || atts[0].Meta.PartID != "1.2" ||
		atts[0].StoragePath != "de/deadbeef" {
		t.Fatalf("reconciled attachments = %+v, want one 1.2 row adopting bytes", atts)
	}
	// Sync-time metadata for the same part under an encoded filename
	// merges into the same row instead of double-carding.
	err = st.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: 2,
		Present: []mail.FlagState{{UID: 1}},
		New: []mail.Message{{UID: 1, Subject: "x", DateUnixMilli: 1000,
			HasAttachments: true,
			Attachments: []mail.Attachment{{PartID: "1.2", Filename: "=?utf-8?B?YS5wZGY=?=",
				MimeType: "application/pdf", Encoding: "base64"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	atts, _ = st.Attachments(messageID)
	if len(atts) != 1 || atts[0].StoragePath != "de/deadbeef" {
		t.Fatalf("after resync attachments = %+v, want still one row", atts)
	}
	// Empty fetched set: rows and flag clear.
	if err := st.SaveBody(messageID, mail.BodyContent{Text: "正文"},
		[]mail.Attachment{}); err != nil {
		t.Fatal(err)
	}
	message, _ := st.GetMessage(messageID)
	if len(message.Attachments) != 0 || message.Message.HasAttachments {
		t.Fatalf("after empty reconcile = %+v", message)
	}
}

// TestClaimSentAppendAndRawLifecycle: only one APPEND claimant wins
// per lease; raw_send clears at sent, raw_sent at appended.
func TestClaimSentAppendAndRawLifecycle(t *testing.T) {
	st, account, _ := seedStore(t)
	item, err := st.EnqueueOutbox(OutboxItem{
		AccountID: account.ID, Subject: "x",
		RawSend: []byte("send-copy"), RawSent: []byte("sent-copy-bcc"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FinishOutbox(item.ID, OutboxSent, "", 0, false); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetOutbox(item.ID)
	if len(got.RawSend) != 0 || string(got.RawSent) != "sent-copy-bcc" {
		t.Fatalf("after sent raw = %q/%q", got.RawSend, got.RawSent)
	}
	now := time.Now().UnixMilli()
	first, err := st.ClaimSentAppend(item.ID, now, 60_000)
	if err != nil || !first {
		t.Fatalf("first claim = %v, %v", first, err)
	}
	second, err := st.ClaimSentAppend(item.ID, now, 60_000)
	if err != nil || second {
		t.Fatalf("second claim = %v, %v; want refused", second, err)
	}
	// After the lease expires a crashed APPEND may be retried.
	third, err := st.ClaimSentAppend(item.ID, now+61_000, 60_000)
	if err != nil || !third {
		t.Fatalf("post-lease claim = %v, %v", third, err)
	}
	if err := st.FinishOutbox(item.ID, OutboxSent, "", 0, true); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetOutbox(item.ID)
	if len(got.RawSend) != 0 || len(got.RawSent) != 0 {
		t.Fatalf("after appended raw = %q/%q, want cleared", got.RawSend, got.RawSent)
	}
	if claimed, _ := st.ClaimSentAppend(item.ID, now+999_000, 60_000); claimed {
		t.Fatal("appended item claimed again")
	}
}

// TestEnqueueOutboxDraftIdempotent: a second enqueue for a draft
// already queued/sending returns the existing item.
func TestEnqueueOutboxDraftIdempotent(t *testing.T) {
	st, account, _ := seedStore(t)
	draft, err := st.SaveDraft(Draft{AccountID: account.ID, Subject: "d"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := st.EnqueueOutbox(OutboxItem{
		AccountID: account.ID, DraftID: draft.ID, Subject: "d",
		RawSend: []byte("r"), RawSent: []byte("r")})
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.EnqueueOutbox(OutboxItem{
		AccountID: account.ID, DraftID: draft.ID, Subject: "d",
		RawSend: []byte("r"), RawSent: []byte("r")})
	if err != nil || second.ID != first.ID {
		t.Fatalf("second enqueue = %+v, %v; want same item %d", second, err, first.ID)
	}
	items, _ := st.ListOutbox(0)
	if len(items) != 1 {
		t.Fatalf("outbox = %+v, want one item", items)
	}
}

// TestAttachmentPathReferenced: attachment rows and drafts both keep
// a content-addressed file alive.
func TestAttachmentPathReferenced(t *testing.T) {
	st, account, folder := seedStore(t)
	if err := st.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: 2,
		Present: []mail.FlagState{{UID: 1}},
		New: []mail.Message{{UID: 1, Subject: "x", DateUnixMilli: 1000,
			HasAttachments: true,
			Attachments:    []mail.Attachment{{PartID: "2", Filename: "a.pdf"}}}},
	}); err != nil {
		t.Fatal(err)
	}
	pending, _ := st.PendingBodies(account.ID, 10)
	atts, _ := st.Attachments(pending[0].MessageID)
	if err := st.MarkAttachmentDownloaded(atts[0].ID, "aa", "aa/aa", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveDraft(Draft{AccountID: account.ID, Subject: "d",
		Attachments: []DraftAttachment{{Filename: "b.pdf", StoragePath: "bb/bb"}}}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		"aa/aa": true, "bb/bb": true, "cc/cc": false,
	} {
		got, err := st.AttachmentPathReferenced(path)
		if err != nil || got != want {
			t.Fatalf("referenced(%q) = %v, %v; want %v", path, got, err, want)
		}
	}
	paths, err := st.AccountAttachmentPaths(account.ID)
	if err != nil || len(paths) != 2 {
		t.Fatalf("account paths = %v, %v; want both files", paths, err)
	}
}
