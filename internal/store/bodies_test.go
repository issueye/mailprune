package store

import (
	"database/sql"
	"testing"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/secretbox"
)

func seedStore(t *testing.T) (*Store, Account, Folder) {
	t.Helper()
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := OpenMemory(box)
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
	folder, err := st.UpsertFolder(account.ID, mail.Folder{
		Name: "INBOX", Delimiter: '/', Special: mail.SpecialInbox, Selectable: true})
	if err != nil {
		t.Fatal(err)
	}
	return st, account, folder
}

// TestBodyAndSearch: envelope sync leaves bodies pending; SaveBody
// lands text/links/attachments and indexes it; FTS trigram finds CJK
// substrings, short terms fall back to LIKE, filters narrow.
func TestBodyAndSearch(t *testing.T) {
	st, account, folder := seedStore(t)
	if version, err := st.SchemaVersion(); err != nil || version != 10 {
		t.Fatalf("schema version = %d, %v; want 10", version, err)
	}
	err := st.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: 3,
		Present: []mail.FlagState{{UID: 1}, {UID: 2, Seen: true}},
		New: []mail.Message{
			{UID: 1, Subject: "发布计划", FromName: "产品团队",
				FromAddr: "team@example.com", DateUnixMilli: 2000,
				HasAttachments: true,
				Attachments: []mail.Attachment{{PartID: "2", Filename: "清单.xlsx",
					MimeType: "application/vnd.ms-excel", Size: 42, Encoding: "base64"}}},
			{UID: 2, Subject: "Weekly report", FromName: "Alice",
				FromAddr: "alice@example.com", DateUnixMilli: 1000, Seen: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := st.PendingBodies(account.ID, 10)
	if err != nil || len(pending) != 2 || pending[0].UID != 1 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	if err := st.SaveBody(pending[0].MessageID, mail.BodyContent{
		Text:         "本周五下午发版，请确认清单",
		RemoteImages: true,
		Links:        []mail.Link{{Text: "查看", URL: "https://real.example/x", Domain: "real.example"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	message, err := st.GetMessage(pending[0].MessageID)
	if err != nil || !message.Message.BodyFetched ||
		message.Message.Snippet == "" || len(message.Attachments) != 1 ||
		message.Attachments[0].Meta.PartID != "2" ||
		len(message.Message.Links) != 1 {
		t.Fatalf("message = %+v, %v", message, err)
	}

	// FTS trigram: CJK substring and subject.
	hits, err := st.Search(SearchQuery{Text: "下午发版"})
	if err != nil || len(hits) != 1 || hits[0].Message.Subject != "发布计划" {
		t.Fatalf("fts body hits = %+v, %v", hits, err)
	}
	// Short term: LIKE fallback.
	hits, err = st.Search(SearchQuery{Text: "发版"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("like hits = %+v, %v", hits, err)
	}
	// Sender + attachment/date/account filters.
	hits, _ = st.Search(SearchQuery{Text: "alice@example"})
	if len(hits) != 1 || hits[0].Message.Subject != "Weekly report" {
		t.Fatalf("sender hits = %+v", hits)
	}
	hits, _ = st.Search(SearchQuery{Text: "发布计划", HasAttachments: true})
	if len(hits) != 1 {
		t.Fatalf("attachment filter hits = %+v", hits)
	}
	hits, _ = st.Search(SearchQuery{Text: "发布计划", FromMs: 3000})
	if len(hits) != 0 {
		t.Fatalf("date filter hits = %+v", hits)
	}
	hits, _ = st.Search(SearchQuery{Text: "发布计划", AccountID: account.ID + 99})
	if len(hits) != 0 {
		t.Fatalf("account filter hits = %+v", hits)
	}

	// Images-allowed survives a body refetch.
	if err := st.SetImagesAllowed(pending[0].MessageID, true); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveBody(pending[0].MessageID,
		mail.BodyContent{Text: "新正文内容在这里"}, nil); err != nil {
		t.Fatal(err)
	}
	message, _ = st.GetMessage(pending[0].MessageID)
	if !message.Message.ImagesAllowed {
		t.Fatal("images_allowed reset by refetch")
	}
	hits, _ = st.Search(SearchQuery{Text: "新正文"})
	if len(hits) != 1 {
		t.Fatalf("refetched body not indexed: %+v", hits)
	}

	// Expunge removes the FTS row too.
	err = st.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 1, UIDNext: 3,
		Present: []mail.FlagState{{UID: 2, Seen: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	hits, _ = st.Search(SearchQuery{Text: "新正文"})
	if len(hits) != 0 {
		t.Fatalf("expunged mail still searchable: %+v", hits)
	}
}

// TestMigrateV2ToV3Backfills: a P1 database (body in messages.body_text,
// attachment metadata in attachments_json) upgrades with bodies,
// attachments and the FTS index backfilled.
func TestMigrateV2ToV3Backfills(t *testing.T) {
	path := t.TempDir() + "/mailprune.db"
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	// Minimal v2 shape: only the tables/columns v3 reads.
	stmts := []string{
		`CREATE TABLE accounts (id INTEGER PRIMARY KEY, email TEXT, display_name TEXT,
			provider_kind TEXT, imap_host TEXT, imap_port INTEGER, imap_security TEXT,
			smtp_host TEXT, smtp_port INTEGER, smtp_security TEXT, auth_kind TEXT,
			secret_encrypted TEXT, enabled INTEGER, created_at INTEGER, updated_at INTEGER)`,
		`CREATE TABLE folders (id INTEGER PRIMARY KEY, account_id INTEGER, name TEXT,
			delimiter TEXT, special TEXT, selectable INTEGER, uid_validity INTEGER,
			uid_next INTEGER, last_sync_at INTEGER, sync_state TEXT, sync_error TEXT)`,
		`CREATE TABLE messages (id INTEGER PRIMARY KEY, account_id INTEGER,
			folder_id INTEGER, uid INTEGER, message_id TEXT, subject TEXT,
			from_name TEXT, from_addr TEXT, to_addrs TEXT, date_ms INTEGER,
			snippet TEXT, body_text TEXT, remote_images INTEGER, seen INTEGER,
			flagged INTEGER, has_attachments INTEGER, size INTEGER,
			attachments_json TEXT, UNIQUE(folder_id, uid))`,
		`INSERT INTO accounts VALUES (1,'user@example.com','','manual','imap.example.com',
			993,'tls','smtp.example.com',465,'tls','password','x',1,0,0)`,
		`INSERT INTO folders VALUES (1,1,'INBOX','/','inbox',1,1,2,0,'ok','')`,
		`INSERT INTO messages VALUES (1,1,1,1,'','旧邮件主题','Alice','alice@example.com',
			'',1000,'旧正文摘要','旧正文内容可搜索',0,0,0,1,10,
			'[{"Filename":"old.pdf","MimeType":"application/pdf","Size":3}]')`,
		`PRAGMA user_version = 2`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed v2: %v", err)
		}
	}
	_ = db.Close()

	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := Open(path, box)
	if err != nil {
		t.Fatalf("Open v2 db: %v", err)
	}
	t.Cleanup(st.Close)
	if version, _ := st.SchemaVersion(); version != 10 {
		t.Fatalf("version = %d, want 10", version)
	}
	message, err := st.GetMessage(1)
	if err != nil || message.Message.BodyText != "旧正文内容可搜索" ||
		len(message.Attachments) != 1 ||
		message.Attachments[0].Meta.Filename != "old.pdf" {
		t.Fatalf("migrated message = %+v, %v", message, err)
	}
	hits, err := st.Search(SearchQuery{Text: "内容可搜"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("migrated search hits = %+v, %v", hits, err)
	}
}

// TestOutboxClaimGuard: only one claimant wins; uncertain items are
// never due automatically.
func TestOutboxClaimGuard(t *testing.T) {
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	account, err := st.CreateAccount(mail.Settings{
		Email: "user@example.com", IMAPHost: "imap.example.com", IMAPPort: 993,
		SMTPHost: "smtp.example.com", SMTPPort: 465,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	item, err := st.EnqueueOutbox(OutboxItem{
		AccountID: account.ID, Subject: "x",
		RawSend: []byte("raw"), RawSent: []byte("raw"),
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := st.ClaimOutbox(item.ID)
	if err != nil || !first {
		t.Fatalf("first claim = %v, %v", first, err)
	}
	second, err := st.ClaimOutbox(item.ID)
	if err != nil || second {
		t.Fatalf("second claim = %v, %v; want refused", second, err)
	}
	if err := st.FinishOutbox(item.ID, OutboxUncertain, "中断", 0, false); err != nil {
		t.Fatal(err)
	}
	due, err := st.DueOutbox(1 << 62)
	if err != nil || len(due) != 0 {
		t.Fatalf("uncertain due = %+v, %v", due, err)
	}
}
