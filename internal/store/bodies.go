package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
)

// Attachment is one stored attachment: metadata plus download state.
// StoragePath is relative to the attachments directory (content
// addressed by SHA256) and empty until downloaded.
type Attachment struct {
	ID           int64
	MessageID    int64
	Meta         mail.Attachment
	SHA256       string
	StoragePath  string
	DownloadedAt int64
}

// Downloaded reports whether the bytes are on local disk.
func (a Attachment) Downloaded() bool { return a.StoragePath != "" }

// backfillAttachments moves P1's attachments_json metadata into the
// attachments table. Idempotent: rows already present are skipped.
// Legacy rows have no part_id; opening the message refetches the body
// and SaveBody replaces them with structured metadata.
func (s *Store) backfillAttachments() error {
	rows, err := s.db.Query(`SELECT id, attachments_json FROM messages
		WHERE attachments_json != '[]' AND attachments_json != ''`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type legacy struct {
		id   int64
		meta []mail.Attachment
	}
	var pending []legacy
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		var meta []mail.Attachment
		if json.Unmarshal([]byte(raw), &meta) == nil && len(meta) > 0 {
			pending = append(pending, legacy{id, meta})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range pending {
		for _, meta := range item.meta {
			if _, err := s.db.Exec(`INSERT OR IGNORE INTO attachments
				(message_id, part_id, filename, mime_type, size, content_id, encoding, inline)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				item.id, meta.PartID, meta.Filename, meta.MimeType, meta.Size,
				meta.ContentID, meta.Encoding, boolToInt(meta.Inline)); err != nil {
				return fmt.Errorf("store: backfill attachments: %w", err)
			}
		}
	}
	return nil
}

const attachmentColumns = `id, message_id, part_id, filename, mime_type, size,
	content_id, encoding, inline, sha256, storage_path, downloaded_at`

func scanAttachment(row interface{ Scan(...any) error }) (Attachment, error) {
	var a Attachment
	var inline int
	err := row.Scan(&a.ID, &a.MessageID, &a.Meta.PartID, &a.Meta.Filename,
		&a.Meta.MimeType, &a.Meta.Size, &a.Meta.ContentID, &a.Meta.Encoding,
		&inline, &a.SHA256, &a.StoragePath, &a.DownloadedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Attachment{}, ErrNotFound
	}
	a.Meta.Inline = inline != 0
	return a, err
}

// Attachments returns one message's attachment rows, part order.
func (s *Store) Attachments(messageID int64) ([]Attachment, error) {
	rows, err := s.db.Query(`SELECT `+attachmentColumns+`
		FROM attachments WHERE message_id=? ORDER BY part_id, id`, messageID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Attachment{}
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAttachment returns one attachment row.
func (s *Store) GetAttachment(id int64) (Attachment, error) {
	return scanAttachment(s.db.QueryRow(
		`SELECT `+attachmentColumns+` FROM attachments WHERE id=?`, id))
}

// upsertAttachmentMeta records metadata without touching download state.
func upsertAttachmentMeta(tx *sql.Tx, messageID int64, meta mail.Attachment) error {
	_, err := tx.Exec(`INSERT INTO attachments
		(message_id, part_id, filename, mime_type, size, content_id, encoding, inline)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id, part_id, filename) DO UPDATE SET
			mime_type=excluded.mime_type,
			size=CASE WHEN excluded.size > 0 THEN excluded.size ELSE attachments.size END,
			content_id=excluded.content_id, encoding=excluded.encoding,
			inline=excluded.inline`,
		messageID, meta.PartID, meta.Filename, meta.MimeType, meta.Size,
		meta.ContentID, meta.Encoding, boolToInt(meta.Inline))
	return err
}

// MarkAttachmentDownloaded stamps content-addressed storage on a row.
func (s *Store) MarkAttachmentDownloaded(id int64, sha256, storagePath string, size int64) error {
	_, err := s.db.Exec(`UPDATE attachments SET sha256=?, storage_path=?,
		downloaded_at=?, size=CASE WHEN ? > 0 THEN ? ELSE size END WHERE id=?`,
		sha256, storagePath, time.Now().UnixMilli(), size, size, id)
	return err
}

// SaveBody stores a fetched body, refreshes the snippet and the FTS
// body column, and merges any attachment metadata the fetch carried.
// images_allowed survives a refetch: the user's per-message choice is
// not the server's to reset.
func (s *Store) SaveBody(messageID int64, body mail.BodyContent, attachments []mail.Attachment) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	links, _ := json.Marshal(body.Links)
	if body.Links == nil {
		links = []byte("[]")
	}
	if _, err := tx.Exec(`INSERT INTO message_bodies
		(message_id, text_plain, remote_images, links_json, fetched_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			text_plain=excluded.text_plain, remote_images=excluded.remote_images,
			links_json=excluded.links_json, fetched_at=excluded.fetched_at`,
		messageID, body.Text, boolToInt(body.RemoteImages), string(links),
		time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("store: save body: %w", err)
	}
	if _, err := tx.Exec(`UPDATE messages SET snippet=?,
		references_hdr=CASE WHEN ? != '' THEN ? ELSE references_hdr END,
		cc_addrs=CASE WHEN cc_addrs='' THEN ? ELSE cc_addrs END
		WHERE id=?`,
		snippetOf(body.Text), body.References, body.References,
		body.CcAddrs, messageID); err != nil {
		return err
	}
	for _, meta := range attachments {
		if meta.PartID == "" {
			continue
		}
		if err := upsertAttachmentMeta(tx, messageID, meta); err != nil {
			return err
		}
	}
	// Drop legacy metadata rows (no part id) once structured rows exist.
	if len(attachments) > 0 {
		if _, err := tx.Exec(`DELETE FROM attachments
			WHERE message_id=? AND part_id=''`, messageID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE messages SET has_attachments=1 WHERE id=?`,
			messageID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE messages_fts SET body=? WHERE rowid=?`,
		body.Text, messageID); err != nil {
		return fmt.Errorf("store: index body: %w", err)
	}
	return tx.Commit()
}

// SetImagesAllowed records the per-message remote-image choice.
func (s *Store) SetImagesAllowed(messageID int64, allowed bool) error {
	_, err := s.db.Exec(`INSERT INTO message_bodies (message_id, images_allowed)
		VALUES (?, ?)
		ON CONFLICT(message_id) DO UPDATE SET images_allowed=excluded.images_allowed`,
		messageID, boolToInt(allowed))
	return err
}

// BodyRef identifies one message whose body is not yet fetched.
type BodyRef struct {
	MessageID  int64
	FolderName string
	UID        uint32
}

// PendingBodies returns newest-first messages of one account without a
// fetched body, for progressive background fetch.
func (s *Store) PendingBodies(accountID int64, limit int) ([]BodyRef, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT m.id, f.name, m.uid FROM messages m
		JOIN folders f ON f.id=m.folder_id
		LEFT JOIN message_bodies b ON b.message_id=m.id
		WHERE m.account_id=? AND (b.message_id IS NULL OR b.fetched_at=0)
		ORDER BY m.date_ms DESC, m.id DESC LIMIT ?`, accountID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []BodyRef{}
	for rows.Next() {
		var ref BodyRef
		if err := rows.Scan(&ref.MessageID, &ref.FolderName, &ref.UID); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

func snippetOf(body string) string {
	flat := strings.Join(strings.Fields(body), " ")
	runes := []rune(flat)
	if len(runes) > 120 {
		return string(runes[:120]) + "…"
	}
	return flat
}

// SearchQuery is one local full-text search. AccountID 0 searches every
// account; FolderID/Special narrow to a folder view; dates are unix
// millis, 0 means unbounded.
type SearchQuery struct {
	Text           string
	AccountID      int64
	FolderID       int64
	Special        mail.SpecialUse
	FromMs         int64
	ToMs           int64
	HasAttachments bool
	Limit          int
}

// Search runs the query against the local index only (offline-safe).
// Terms of 3+ runes go through FTS5 trigram (substring match, works
// for CJK); any shorter term falls back to LIKE over the same columns,
// since trigram cannot index it.
func (s *Store) Search(q SearchQuery) ([]Message, error) {
	terms := strings.Fields(q.Text)
	if len(terms) == 0 {
		return []Message{}, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	useFTS := true
	for _, term := range terms {
		if len([]rune(term)) < 3 {
			useFTS = false
		}
	}
	query := `SELECT ` + messageColumns + ` FROM messages m
		JOIN accounts a ON a.id=m.account_id
		JOIN folders f ON f.id=m.folder_id
		LEFT JOIN message_bodies b ON b.message_id=m.id WHERE `
	var args []any
	if useFTS {
		quoted := make([]string, len(terms))
		for i, term := range terms {
			quoted[i] = `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
		}
		query += `m.id IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)`
		args = append(args, strings.Join(quoted, " "))
	} else {
		for _, term := range terms {
			query += `(m.subject LIKE ? ESCAPE '\' OR m.from_name LIKE ? ESCAPE '\'
				OR m.from_addr LIKE ? ESCAPE '\'
				OR COALESCE(b.text_plain,'') LIKE ? ESCAPE '\') AND `
			like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(term) + "%"
			args = append(args, like, like, like, like)
		}
		query = strings.TrimSuffix(query, " AND ")
	}
	if q.AccountID != 0 {
		query += ` AND m.account_id=?`
		args = append(args, q.AccountID)
	}
	if q.FolderID != 0 {
		query += ` AND m.folder_id=?`
		args = append(args, q.FolderID)
	} else if q.Special != "" {
		query += ` AND f.special=?`
		args = append(args, q.Special)
	}
	if q.FromMs > 0 {
		query += ` AND m.date_ms>=?`
		args = append(args, q.FromMs)
	}
	if q.ToMs > 0 {
		query += ` AND m.date_ms<=?`
		args = append(args, q.ToMs)
	}
	if q.HasAttachments {
		query += ` AND m.has_attachments=1`
	}
	query += ` ORDER BY m.date_ms DESC, m.id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
