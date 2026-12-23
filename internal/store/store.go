// Package store is SQLite persistence. Account secrets are encrypted with
// secretbox before they reach the database and masked on every way out;
// only Secret() returns plaintext, for the connection path alone.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/secretbox"
)

// ErrNotFound means the row does not exist.
var ErrNotFound = errors.New("store: not found")

// ErrDecrypt means a stored credential cannot be decrypted with the
// current key — almost always the .secret.key file was replaced,
// lost or restored from a different data directory. It is surfaced
// verbatim in account state instead of being swallowed into an
// empty mask or a cryptic cipher error, because the fix (restore
// the matching key, or re-add the account) is the user's to make.
var ErrDecrypt = errors.New("凭据解密失败：密钥文件与数据库不匹配（.secret.key 可能被替换或丢失），请恢复备份中的 .secret.key 后重启，或删除账号重新添加")

// decryptSecret decrypts one stored credential, translating any
// failure into ErrDecrypt with the underlying cause attached.
func (s *Store) decryptSecret(encrypted string) (string, error) {
	plain, err := s.box.Decrypt(encrypted)
	if err != nil {
		return "", fmt.Errorf("%w（%v）", ErrDecrypt, err)
	}
	return plain, nil
}

// Store owns the database handle.
type Store struct {
	db  *sql.DB
	box *secretbox.Box
}

// Account is one stored account. SecretMask is the only secret-shaped field
// that ever leaves the store in a list or detail read.
type Account struct {
	ID         int64
	Settings   mail.Settings
	SecretMask string
	Enabled    bool
	CreatedAt  int64
	UpdatedAt  int64
	// DecryptFailed reports that the stored credential does not
	// decrypt with the current key (see ErrDecrypt); the UI shows
	// it instead of a mask so the mismatch is never silent.
	DecryptFailed bool
	// ProxyPasswordMask masks the custom proxy password (Settings
	// never carries it in reads); empty when none is stored.
	ProxyPasswordMask string
}

// Open opens (creating if needed) the SQLite file at path.
func Open(path string, box *secretbox.Box) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, box: box}
	if err := s.Migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// OpenMemory is the test store.
func OpenMemory(box *secretbox.Box) (*Store, error) {
	db, err := sql.Open("sqlite", "file::memory:?_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, box: box}
	if err := s.Migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// migrations is the versioned schema history. Index i upgrades the
// database from user_version i to i+1; never edit a shipped entry, only
// append. Each step runs in its own transaction with the version bump.
var migrations = []string{
	// v1: accounts (P0).
	`CREATE TABLE IF NOT EXISTS accounts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		email TEXT NOT NULL UNIQUE,
		display_name TEXT NOT NULL DEFAULT '',
		provider_kind TEXT NOT NULL DEFAULT 'manual',
		imap_host TEXT NOT NULL,
		imap_port INTEGER NOT NULL,
		imap_security TEXT NOT NULL DEFAULT 'tls',
		smtp_host TEXT NOT NULL,
		smtp_port INTEGER NOT NULL,
		smtp_security TEXT NOT NULL DEFAULT 'tls',
		auth_kind TEXT NOT NULL DEFAULT 'password',
		secret_encrypted TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	)`,
	// v2: folders + messages (P1 sync & reading).
	`CREATE TABLE IF NOT EXISTS folders (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		delimiter TEXT NOT NULL DEFAULT '',
		special TEXT NOT NULL DEFAULT '',
		selectable INTEGER NOT NULL DEFAULT 1,
		uid_validity INTEGER NOT NULL DEFAULT 0,
		uid_next INTEGER NOT NULL DEFAULT 0,
		last_sync_at INTEGER NOT NULL DEFAULT 0,
		sync_state TEXT NOT NULL DEFAULT 'never',
		sync_error TEXT NOT NULL DEFAULT '',
		UNIQUE(account_id, name)
	);
	CREATE TABLE IF NOT EXISTS messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
		folder_id INTEGER NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
		uid INTEGER NOT NULL,
		message_id TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		from_name TEXT NOT NULL DEFAULT '',
		from_addr TEXT NOT NULL DEFAULT '',
		to_addrs TEXT NOT NULL DEFAULT '',
		date_ms INTEGER NOT NULL DEFAULT 0,
		snippet TEXT NOT NULL DEFAULT '',
		body_text TEXT NOT NULL DEFAULT '',
		remote_images INTEGER NOT NULL DEFAULT 0,
		seen INTEGER NOT NULL DEFAULT 0,
		flagged INTEGER NOT NULL DEFAULT 0,
		has_attachments INTEGER NOT NULL DEFAULT 0,
		size INTEGER NOT NULL DEFAULT 0,
		attachments_json TEXT NOT NULL DEFAULT '[]',
		UNIQUE(folder_id, uid)
	);
	CREATE INDEX IF NOT EXISTS idx_messages_folder_date ON messages(folder_id, date_ms DESC);
	CREATE INDEX IF NOT EXISTS idx_messages_account_date ON messages(account_id, date_ms DESC)`,
	// v3: bodies, attachments, full-text index (P2). Bodies move out of
	// messages.body_text (kept for compatibility, no longer written);
	// existing bodies and the FTS index are backfilled here, attachment
	// metadata from attachments_json is backfilled in Go after migration.
	`CREATE TABLE IF NOT EXISTS message_bodies (
		message_id INTEGER PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
		text_plain TEXT NOT NULL DEFAULT '',
		remote_images INTEGER NOT NULL DEFAULT 0,
		images_allowed INTEGER NOT NULL DEFAULT 0,
		links_json TEXT NOT NULL DEFAULT '[]',
		fetched_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS attachments (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
		part_id TEXT NOT NULL DEFAULT '',
		filename TEXT NOT NULL DEFAULT '',
		mime_type TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0,
		content_id TEXT NOT NULL DEFAULT '',
		encoding TEXT NOT NULL DEFAULT '',
		inline INTEGER NOT NULL DEFAULT 0,
		sha256 TEXT NOT NULL DEFAULT '',
		storage_path TEXT NOT NULL DEFAULT '',
		downloaded_at INTEGER NOT NULL DEFAULT 0,
		UNIQUE(message_id, part_id, filename)
	);
	CREATE INDEX IF NOT EXISTS idx_attachments_message ON attachments(message_id);
	INSERT OR IGNORE INTO message_bodies (message_id, text_plain, remote_images, fetched_at)
		SELECT id, body_text, remote_images, 0 FROM messages WHERE body_text != '';
	CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
		subject, from_name, from_addr, body, tokenize='trigram');
	INSERT INTO messages_fts (rowid, subject, from_name, from_addr, body)
		SELECT m.id, m.subject, m.from_name, m.from_addr, COALESCE(b.text_plain, '')
		FROM messages m LEFT JOIN message_bodies b ON b.message_id = m.id`,
	// v4: compose/send (P3). Cc + References on messages for reply-all
	// and threading; drafts (local-first, synced to the Drafts folder);
	// outbox queue with honest states — uncertain means the DATA phase
	// was interrupted and the message may already be delivered, so it
	// must never auto-resend.
	`ALTER TABLE messages ADD COLUMN cc_addrs TEXT NOT NULL DEFAULT '';
	ALTER TABLE messages ADD COLUMN references_hdr TEXT NOT NULL DEFAULT '';
	CREATE TABLE IF NOT EXISTS drafts (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
		to_addrs TEXT NOT NULL DEFAULT '',
		cc_addrs TEXT NOT NULL DEFAULT '',
		bcc_addrs TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		body TEXT NOT NULL DEFAULT '',
		in_reply_to TEXT NOT NULL DEFAULT '',
		references_hdr TEXT NOT NULL DEFAULT '',
		attachments_json TEXT NOT NULL DEFAULT '[]',
		remote_folder TEXT NOT NULL DEFAULT '',
		remote_uid INTEGER NOT NULL DEFAULT 0,
		dirty INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_drafts_account ON drafts(account_id, updated_at DESC);
	CREATE TABLE IF NOT EXISTS outbox (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
		draft_id INTEGER NOT NULL DEFAULT 0,
		message_id TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		recipients TEXT NOT NULL DEFAULT '',
		raw_send BLOB NOT NULL,
		raw_sent BLOB NOT NULL,
		state TEXT NOT NULL DEFAULT 'queued',
		attempts INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		next_retry_at INTEGER NOT NULL DEFAULT 0,
		sent_appended INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_outbox_state ON outbox(state, next_retry_at)`,
	// v5: offline write-back queue (P4). Local ops apply optimistically
	// and replay in order; conflict is terminal until a human retries
	// or dismisses it. Subject/from snapshots keep the pending list
	// readable after the local message row is gone (move/delete).
	`CREATE TABLE IF NOT EXISTS pending_ops (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
		message_id INTEGER NOT NULL DEFAULT 0,
		op TEXT NOT NULL,
		folder_id INTEGER NOT NULL DEFAULT 0,
		folder_name TEXT NOT NULL DEFAULT '',
		uid INTEGER NOT NULL DEFAULT 0,
		uid_validity INTEGER NOT NULL DEFAULT 0,
		target_folder TEXT NOT NULL DEFAULT '',
		target_special TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		from_addr TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL DEFAULT 'pending',
		attempts INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		next_retry_at INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_pending_ops_account ON pending_ops(account_id, state, id)`,
	// v6: OAuth2 (P5). client_id is not a secret; the refresh token is
	// secretbox-encrypted in its own column. secret_encrypted stays
	// empty for OAuth accounts.
	`ALTER TABLE accounts ADD COLUMN oauth_client_id TEXT NOT NULL DEFAULT '';
	ALTER TABLE accounts ADD COLUMN oauth_refresh_encrypted TEXT NOT NULL DEFAULT ''`,
	// v7: data-safety batch (P6).
	// - body_version: bodies stored before charset transcoding and
	//   BODYSTRUCTURE part numbering may be mojibake / misnumbered;
	//   clearing fetched_at makes them refetch (progressively and on
	//   open) while the old text stays readable until replaced.
	// - attachments: one row per (message, part) — sync-time and
	//   fetch-time metadata for the same part must not double-card.
	// - messages_fts has no foreign keys: drop rows orphaned by past
	//   account/folder deletions.
	// - outbox rows already sent+appended keep no raw copies (the
	//   Sent copy carries Bcc; it must not linger).
	`ALTER TABLE message_bodies ADD COLUMN body_version INTEGER NOT NULL DEFAULT 0;
	UPDATE message_bodies SET fetched_at=0 WHERE fetched_at != 0;
	DELETE FROM attachments WHERE id IN (
		SELECT id FROM (
			SELECT id, ROW_NUMBER() OVER (
				PARTITION BY message_id, part_id
				ORDER BY (storage_path != '') DESC, id) AS rn
			FROM attachments WHERE part_id != '')
		WHERE rn > 1);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_attachments_message_part
		ON attachments(message_id, part_id) WHERE part_id != '';
	DELETE FROM messages_fts WHERE rowid NOT IN (SELECT id FROM messages);
	UPDATE outbox SET raw_send='', raw_sent=''
		WHERE state='sent' AND sent_appended=1`,
	// v8: real-server batch (P7).
	// - oauth_client_secret_encrypted: the desktop-app client_secret
	//   (not actually secret for installed apps, but encrypted at
	//   rest like every other credential).
	// - folders server counts: total/unread as the server reports
	//   them (including older mail past the initial-fetch cap) plus
	//   how many older messages are still unsynced, so badges and
	//   the UI never under-report.
	`ALTER TABLE accounts ADD COLUMN oauth_client_secret_encrypted TEXT NOT NULL DEFAULT '';
	ALTER TABLE folders ADD COLUMN server_total INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE folders ADD COLUMN server_unread INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE folders ADD COLUMN unsynced_older INTEGER NOT NULL DEFAULT 0`,
	// v9: queue/race/experience batch (P8).
	// - messages reply_to/bcc: replies prefer Reply-To over From;
	//   Bcc (only present on own sent/draft copies) lets a draft
	//   created by another client reopen for editing intact.
	// - pending_ops message_id_hdr/copy_done: move retries are
	//   idempotent (no duplicate copy after COPY succeeded).
	// - outbox draft_updated_at: a draft edited after queueing is
	//   not deleted when the queued copy is delivered.
	// - drafts message_id: stable identity for the server copy.
	// - draft_tombstones: server draft copies whose deletion is
	//   still owed (deleted locally while offline), retried after
	//   sync instead of resurfacing as orphan drafts.
	`ALTER TABLE messages ADD COLUMN reply_to_name TEXT NOT NULL DEFAULT '';
	ALTER TABLE messages ADD COLUMN reply_to_addr TEXT NOT NULL DEFAULT '';
	ALTER TABLE messages ADD COLUMN bcc_addrs TEXT NOT NULL DEFAULT '';
	ALTER TABLE pending_ops ADD COLUMN message_id_hdr TEXT NOT NULL DEFAULT '';
	ALTER TABLE pending_ops ADD COLUMN copy_done INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE outbox ADD COLUMN draft_updated_at INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE drafts ADD COLUMN message_id TEXT NOT NULL DEFAULT '';
	CREATE TABLE IF NOT EXISTS draft_tombstones (
		account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
		folder_name TEXT NOT NULL,
		uid INTEGER NOT NULL,
		created_at INTEGER NOT NULL,
		PRIMARY KEY (account_id, folder_name, uid)
	)`,
	// v10: WebView body rendering (P11). text_html keeps the raw
	// HTML part beside the plain text; body_version 2 makes bodies
	// stored before HTML capture refetch progressively and on open
	// (old text stays readable until replaced).
	`ALTER TABLE message_bodies ADD COLUMN text_html TEXT NOT NULL DEFAULT ''`,
	// v11: network proxy (P17). Per-account proxy_mode
	// (inherit/direct/custom, default inherit so existing accounts
	// follow the global setting — which itself defaults to direct,
	// so nothing changes until the user configures a proxy). The
	// custom proxy password is secretbox-encrypted like every
	// credential. app_settings holds the global proxy as JSON with
	// its password likewise encrypted.
	`ALTER TABLE accounts ADD COLUMN proxy_mode TEXT NOT NULL DEFAULT 'inherit';
	ALTER TABLE accounts ADD COLUMN proxy_kind TEXT NOT NULL DEFAULT '';
	ALTER TABLE accounts ADD COLUMN proxy_host TEXT NOT NULL DEFAULT '';
	ALTER TABLE accounts ADD COLUMN proxy_port INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE accounts ADD COLUMN proxy_username TEXT NOT NULL DEFAULT '';
	ALTER TABLE accounts ADD COLUMN proxy_password_encrypted TEXT NOT NULL DEFAULT '';
	CREATE TABLE IF NOT EXISTS app_settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL DEFAULT ''
	)`,
}

// SchemaVersion returns the database user_version after migration.
func (s *Store) SchemaVersion() (int, error) {
	var v int
	err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v)
	return v, err
}

// Migrate applies pending schema migrations in order. Idempotent; a
// database from a newer build is refused rather than silently mangled.
func (s *Store) Migrate() error {
	current, err := s.SchemaVersion()
	if err != nil {
		return fmt.Errorf("store: read schema version: %w", err)
	}
	if current > len(migrations) {
		return fmt.Errorf("store: schema version %d is newer than this build supports (%d)", current, len(migrations))
	}
	for v := current; v < len(migrations); v++ {
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("store: migrate v%d: %w", v+1, err)
		}
		for _, stmt := range splitSQLStatements(migrations[v]) {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if _, err := tx.Exec(stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("store: migrate v%d: %w", v+1, err)
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v+1)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: migrate v%d: %w", v+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: migrate v%d: %w", v+1, err)
		}
	}
	return s.backfillAttachments()
}

// splitSQLStatements splits a migration into statements on
// semicolons that are outside string literals and comments. The
// naive strings.Split on ";\n" it replaces broke the moment a
// migration contained a ';' inside a quoted default or a trigger
// body, silently running half a statement.
func splitSQLStatements(script string) []string {
	var out []string
	var b strings.Builder
	runes := []rune(script)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case c == '\'':
			// String literal; '' is an escaped quote inside it.
			b.WriteRune(c)
			for i++; i < len(runes); i++ {
				b.WriteRune(runes[i])
				if runes[i] == '\'' {
					if i+1 < len(runes) && runes[i+1] == '\'' {
						i++
						b.WriteRune(runes[i])
						continue
					}
					break
				}
			}
		case c == '-' && i+1 < len(runes) && runes[i+1] == '-':
			// Line comment: copy through the newline.
			for ; i < len(runes); i++ {
				b.WriteRune(runes[i])
				if runes[i] == '\n' {
					break
				}
			}
		case c == ';':
			if stmt := strings.TrimSpace(b.String()); stmt != "" {
				out = append(out, stmt)
			}
			b.Reset()
		default:
			b.WriteRune(c)
		}
	}
	if stmt := strings.TrimSpace(b.String()); stmt != "" {
		out = append(out, stmt)
	}
	return out
}

// Close releases the database.
func (s *Store) Close() {
	if s.db != nil {
		_ = s.db.Close()
	}
}

const accountColumns = `id, email, display_name, provider_kind,
	imap_host, imap_port, imap_security, smtp_host, smtp_port, smtp_security,
	auth_kind, secret_encrypted, enabled, created_at, updated_at, oauth_client_id,
	oauth_refresh_encrypted, oauth_client_secret_encrypted,
	proxy_mode, proxy_kind, proxy_host, proxy_port, proxy_username,
	proxy_password_encrypted`

func scanAccount(row interface{ Scan(...any) error }, box *secretbox.Box) (Account, error) {
	var a Account
	var encrypted, oauthRefresh, oauthClientSecret, proxyPassword string
	var enabled int
	err := row.Scan(&a.ID, &a.Settings.Email, &a.Settings.DisplayName, &a.Settings.ProviderKind,
		&a.Settings.IMAPHost, &a.Settings.IMAPPort, &a.Settings.IMAPSecurity,
		&a.Settings.SMTPHost, &a.Settings.SMTPPort, &a.Settings.SMTPSecurity,
		&a.Settings.AuthKind, &encrypted, &enabled, &a.CreatedAt, &a.UpdatedAt,
		&a.Settings.OAuthClientID, &oauthRefresh, &oauthClientSecret,
		&a.Settings.ProxyMode, &a.Settings.Proxy.Kind, &a.Settings.Proxy.Host,
		&a.Settings.Proxy.Port, &a.Settings.Proxy.Username, &proxyPassword)
	if err != nil {
		return Account{}, err
	}
	a.Enabled = enabled != 0
	if box != nil && encrypted != "" {
		if plain, err := box.Decrypt(encrypted); err == nil {
			a.SecretMask = secretbox.Mask(plain)
		} else {
			a.DecryptFailed = true
			a.SecretMask = "解密失败"
		}
	}
	// OAuth credentials live in their own columns; a key mismatch
	// must show there too, not only on password accounts.
	if box != nil {
		for _, stored := range []string{oauthRefresh, oauthClientSecret} {
			if stored != "" {
				if _, err := box.Decrypt(stored); err != nil {
					a.DecryptFailed = true
					a.SecretMask = "解密失败"
				}
			}
		}
	}
	if a.Settings.ProxyMode == "" {
		a.Settings.ProxyMode = mail.ProxyInherit
	}
	// The custom proxy password never leaves in Settings; only its
	// mask does, and a key mismatch shows like any credential.
	a.Settings.Proxy.Password = ""
	if box != nil && proxyPassword != "" {
		if plain, err := box.Decrypt(proxyPassword); err == nil {
			a.ProxyPasswordMask = secretbox.Mask(plain)
		} else {
			a.DecryptFailed = true
			a.ProxyPasswordMask = "解密失败"
		}
	}
	if a.Settings.AuthKind == mail.AuthOAuth2 && a.SecretMask == "" {
		a.SecretMask = "OAuth"
	}
	return a, nil
}

// checkEmailFree enforces case-insensitive email uniqueness: the
// column UNIQUE is case-sensitive, but User@x and user@x are the same
// mailbox at every real provider. excludeID skips the account itself.
func (s *Store) checkEmailFree(email string, excludeID int64) error {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM accounts
		WHERE lower(email)=lower(?) AND id != ?`, email, excludeID).Scan(&n)
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("store: account %s already exists", email)
	}
	return nil
}

// CreateAccount encrypts the secret and inserts the account. OAuth
// fields are always cleared: a password account must not carry stale
// OAuth state.
func (s *Store) CreateAccount(settings mail.Settings, secret string) (Account, error) {
	if err := s.checkEmailFree(settings.Email, 0); err != nil {
		return Account{}, err
	}
	settings.OAuthClientID = ""
	encrypted, err := s.box.Encrypt(secret)
	if err != nil {
		return Account{}, err
	}
	proxyMode, proxy := proxyFields(settings)
	proxyPassword, err := s.encryptProxyPassword(proxy.Password)
	if err != nil {
		return Account{}, err
	}
	now := time.Now().UnixMilli()
	res, err := s.db.Exec(`INSERT INTO accounts
		(email, display_name, provider_kind, imap_host, imap_port, imap_security,
		 smtp_host, smtp_port, smtp_security, auth_kind, secret_encrypted, enabled,
		 created_at, updated_at, oauth_client_id,
		 proxy_mode, proxy_kind, proxy_host, proxy_port, proxy_username,
		 proxy_password_encrypted)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		settings.Email, settings.DisplayName, settings.ProviderKind,
		settings.IMAPHost, settings.IMAPPort, settings.IMAPSecurity,
		settings.SMTPHost, settings.SMTPPort, settings.SMTPSecurity,
		settings.AuthKind, encrypted, now, now, settings.OAuthClientID,
		proxyMode, proxy.Kind, proxy.Host, proxy.Port, proxy.Username, proxyPassword)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Account{}, fmt.Errorf("store: account %s already exists", settings.Email)
		}
		return Account{}, fmt.Errorf("store: create account: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetAccount(id)
}

// UpdateAccount rewrites settings; an empty secret keeps the stored
// one. Auth-kind consistency is enforced here so no caller can brick
// an account: flipping to password clears every OAuth field, and an
// OAuth account keeps its refresh token (client_id follows settings,
// client_secret is replaced only when a new one is supplied).
func (s *Store) UpdateAccount(id int64, settings mail.Settings, secret string, enabled bool) (Account, error) {
	return s.updateAccount(id, settings, secret, "", enabled)
}

// UpdateAccountOAuth is UpdateAccount plus an optional replacement
// OAuth client_secret (empty keeps the stored one).
func (s *Store) UpdateAccountOAuth(id int64, settings mail.Settings, secret, clientSecret string, enabled bool) (Account, error) {
	return s.updateAccount(id, settings, secret, clientSecret, enabled)
}

func (s *Store) updateAccount(id int64, settings mail.Settings, secret, clientSecret string, enabled bool) (Account, error) {
	if err := s.checkEmailFree(settings.Email, id); err != nil {
		return Account{}, err
	}
	now := time.Now().UnixMilli()
	// Column fragments decided by auth kind; values stay bound.
	secretClause := ""
	var args []any
	args = append(args, settings.Email, settings.DisplayName, settings.ProviderKind,
		settings.IMAPHost, settings.IMAPPort, settings.IMAPSecurity,
		settings.SMTPHost, settings.SMTPPort, settings.SMTPSecurity,
		settings.AuthKind)
	if secret != "" {
		encrypted, err := s.box.Encrypt(secret)
		if err != nil {
			return Account{}, err
		}
		secretClause = ", secret_encrypted=?"
		args = append(args, encrypted)
	}
	oauthClause := ""
	if settings.AuthKind == mail.AuthOAuth2 {
		oauthClause = ", oauth_client_id=?"
		args = append(args, settings.OAuthClientID)
		if clientSecret != "" {
			encrypted, err := s.box.Encrypt(clientSecret)
			if err != nil {
				return Account{}, err
			}
			oauthClause += ", oauth_client_secret_encrypted=?"
			args = append(args, encrypted)
		}
		if secret == "" {
			// OAuth accounts carry no password secret.
			secretClause = ", secret_encrypted=''"
		}
	} else {
		oauthClause = ", oauth_client_id='', oauth_refresh_encrypted='', oauth_client_secret_encrypted=''"
	}
	// Proxy: mode + endpoint always rewritten; an empty typed
	// password keeps the stored one in custom mode, and leaving
	// custom mode clears endpoint and password together.
	proxyMode, proxy := proxyFields(settings)
	proxyClause := ", proxy_mode=?, proxy_kind=?, proxy_host=?, proxy_port=?, proxy_username=?"
	args = append(args, proxyMode, proxy.Kind, proxy.Host, proxy.Port, proxy.Username)
	switch {
	case proxyMode != mail.ProxyCustom:
		proxyClause += ", proxy_password_encrypted=''"
	case proxy.Password != "":
		encrypted, err := s.box.Encrypt(proxy.Password)
		if err != nil {
			return Account{}, err
		}
		proxyClause += ", proxy_password_encrypted=?"
		args = append(args, encrypted)
	}
	args = append(args, boolToInt(enabled), now, id)
	_, err := s.db.Exec(`UPDATE accounts SET email=?, display_name=?, provider_kind=?,
		imap_host=?, imap_port=?, imap_security=?, smtp_host=?, smtp_port=?,
		smtp_security=?, auth_kind=?`+secretClause+oauthClause+proxyClause+`,
		enabled=?, updated_at=? WHERE id=?`, args...)
	if err != nil {
		return Account{}, fmt.Errorf("store: update account: %w", err)
	}
	return s.GetAccount(id)
}

// ListAccounts returns every account, oldest first, secrets masked.
func (s *Store) ListAccounts() ([]Account, error) {
	rows, err := s.db.Query(`SELECT ` + accountColumns + ` FROM accounts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Account{}
	for rows.Next() {
		a, err := scanAccount(rows, s.box)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAccount returns one account, secret masked.
func (s *Store) GetAccount(id int64) (Account, error) {
	a, err := scanAccount(s.db.QueryRow(`SELECT `+accountColumns+` FROM accounts WHERE id=?`, id), s.box)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	return a, err
}

// Secret returns the decrypted secret for the connection path alone.
// Callers must never log or display it.
func (s *Store) Secret(id int64) (string, error) {
	var encrypted string
	err := s.db.QueryRow(`SELECT secret_encrypted FROM accounts WHERE id=?`, id).Scan(&encrypted)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return s.decryptSecret(encrypted)
}

// DeleteAccount removes the account and everything it owns. The FTS
// index has no foreign keys, so its rows are deleted explicitly in the
// same transaction; folders/messages/bodies/attachments/drafts/outbox
// cascade. Attachment files are the caller's job (content-addressed
// files may be shared with other accounts): collect
// AccountAttachmentPaths first, then delete the unreferenced ones.
func (s *Store) DeleteAccount(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM messages_fts WHERE rowid IN
		(SELECT id FROM messages WHERE account_id=?)`, id); err != nil {
		return fmt.Errorf("store: delete account index: %w", err)
	}
	res, err := tx.Exec(`DELETE FROM accounts WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CreateOAuthAccount inserts an OAuth2 account: no password secret, the
// refresh token encrypted in its own column.
func (s *Store) CreateOAuthAccount(settings mail.Settings, refreshToken, clientSecret string) (Account, error) {
	if err := s.checkEmailFree(settings.Email, 0); err != nil {
		return Account{}, err
	}
	encrypted, err := s.box.Encrypt(refreshToken)
	if err != nil {
		return Account{}, err
	}
	secretEncrypted := ""
	if clientSecret != "" {
		if secretEncrypted, err = s.box.Encrypt(clientSecret); err != nil {
			return Account{}, err
		}
	}
	proxyMode, proxy := proxyFields(settings)
	proxyPassword, err := s.encryptProxyPassword(proxy.Password)
	if err != nil {
		return Account{}, err
	}
	now := time.Now().UnixMilli()
	res, err := s.db.Exec(`INSERT INTO accounts
		(email, display_name, provider_kind, imap_host, imap_port, imap_security,
		 smtp_host, smtp_port, smtp_security, auth_kind, secret_encrypted, enabled,
		 created_at, updated_at, oauth_client_id, oauth_refresh_encrypted,
		 oauth_client_secret_encrypted,
		 proxy_mode, proxy_kind, proxy_host, proxy_port, proxy_username,
		 proxy_password_encrypted)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		settings.Email, settings.DisplayName, settings.ProviderKind,
		settings.IMAPHost, settings.IMAPPort, settings.IMAPSecurity,
		settings.SMTPHost, settings.SMTPPort, settings.SMTPSecurity,
		settings.AuthKind, now, now, settings.OAuthClientID, encrypted, secretEncrypted,
		proxyMode, proxy.Kind, proxy.Host, proxy.Port, proxy.Username, proxyPassword)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Account{}, fmt.Errorf("store: account %s already exists", settings.Email)
		}
		return Account{}, fmt.Errorf("store: create oauth account: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetAccount(id)
}

// OAuthRefresh returns the decrypted refresh token for the token path
// alone. Callers must never log or display it.
func (s *Store) OAuthRefresh(id int64) (string, error) {
	var encrypted string
	err := s.db.QueryRow(`SELECT oauth_refresh_encrypted FROM accounts WHERE id=?`, id).Scan(&encrypted)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if encrypted == "" {
		return "", fmt.Errorf("store: account %d has no oauth refresh token", id)
	}
	return s.decryptSecret(encrypted)
}

// SetOAuthRefresh stores a rotated (or re-authorized) refresh token,
// optionally updating the client_id / client_secret at the same time
// (empty keeps the stored value).
func (s *Store) SetOAuthRefresh(id int64, clientID, clientSecret, refreshToken string) error {
	encrypted, err := s.box.Encrypt(refreshToken)
	if err != nil {
		return err
	}
	secretEncrypted := ""
	if clientSecret != "" {
		if secretEncrypted, err = s.box.Encrypt(clientSecret); err != nil {
			return err
		}
	}
	_, err = s.db.Exec(`UPDATE accounts SET oauth_refresh_encrypted=?,
		oauth_client_id=CASE WHEN ? != '' THEN ? ELSE oauth_client_id END,
		oauth_client_secret_encrypted=CASE WHEN ? != '' THEN ? ELSE oauth_client_secret_encrypted END,
		updated_at=? WHERE id=?`,
		encrypted, clientID, clientID, secretEncrypted, secretEncrypted,
		time.Now().UnixMilli(), id)
	return err
}

// OAuthClientSecret returns the decrypted desktop-app client_secret
// for the token path alone ("" when none is stored). Callers must
// never log or display it.
func (s *Store) OAuthClientSecret(id int64) (string, error) {
	var encrypted string
	err := s.db.QueryRow(`SELECT oauth_client_secret_encrypted FROM accounts WHERE id=?`, id).Scan(&encrypted)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if encrypted == "" {
		return "", nil
	}
	return s.decryptSecret(encrypted)
}
