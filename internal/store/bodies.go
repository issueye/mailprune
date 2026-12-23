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

// currentBodyVersion stamps bodies parsed with charset transcoding,
// BODYSTRUCTURE part numbering and raw HTML capture (P11). Older
// bodies refetch progressively and on open.
const currentBodyVersion = 2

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
		// The metadata now lives in the attachments table; clearing
		// the legacy JSON keeps every later Open from rescanning
		// (and re-inserting) the same rows forever.
		if _, err := s.db.Exec(`UPDATE messages SET attachments_json='[]'
			WHERE id=?`, item.id); err != nil {
			return fmt.Errorf("store: backfill attachments clear: %w", err)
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

// upsertAttachmentMeta records metadata without touching download
// state. A part's identity is (message_id, part_id): sync-time
// BODYSTRUCTURE metadata and fetch-time MIME metadata for the same
// part merge into one row even when their filenames differ in form
// (encoded-word vs decoded), so no duplicate cards appear.
func upsertAttachmentMeta(tx *sql.Tx, messageID int64, meta mail.Attachment) error {
	if meta.PartID != "" {
		res, err := tx.Exec(`UPDATE attachments SET filename=?, mime_type=?,
			size=CASE WHEN ? > 0 THEN ? ELSE size END,
			content_id=?, encoding=?, inline=?
			WHERE message_id=? AND part_id=?`,
			meta.Filename, meta.MimeType, meta.Size, meta.Size,
			meta.ContentID, meta.Encoding, boolToInt(meta.Inline),
			messageID, meta.PartID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
	}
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
// body column, and reconciles attachment metadata to exactly the
// fetched set: rows for parts that no longer exist (including legacy
// leaf-numbered rows from before BODYSTRUCTURE numbering) are deleted
// so no duplicate cards survive a refetch. A downloaded file whose
// part was renumbered is adopted by the new row with the same
// filename, so bytes are not refetched. images_allowed survives a
// refetch: the user's per-message choice is not the server's to reset.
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
		(message_id, text_plain, text_html, remote_images, links_json, fetched_at, body_version)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			text_plain=excluded.text_plain, text_html=excluded.text_html,
			remote_images=excluded.remote_images,
			links_json=excluded.links_json, fetched_at=excluded.fetched_at,
			body_version=excluded.body_version`,
		messageID, body.Text, body.HTML, boolToInt(body.RemoteImages), string(links),
		time.Now().UnixMilli(), currentBodyVersion); err != nil {
		return fmt.Errorf("store: save body: %w", err)
	}
	if _, err := tx.Exec(`UPDATE messages SET snippet=?,
		references_hdr=CASE WHEN ? != '' THEN ? ELSE references_hdr END,
		to_addrs=CASE WHEN to_addrs='' THEN ? ELSE to_addrs END,
		cc_addrs=CASE WHEN cc_addrs='' THEN ? ELSE cc_addrs END,
		bcc_addrs=CASE WHEN bcc_addrs='' THEN ? ELSE bcc_addrs END,
		reply_to_name=CASE WHEN reply_to_addr='' THEN ? ELSE reply_to_name END,
		reply_to_addr=CASE WHEN reply_to_addr='' THEN ? ELSE reply_to_addr END
		WHERE id=?`,
		snippetOf(body.Text), body.References, body.References,
		body.ToAddrs, body.CcAddrs, body.BccAddrs,
		body.ReplyToName, body.ReplyToAddr, messageID); err != nil {
		return err
	}
	// Existing rows, for stale deletion and download adoption.
	type existingRow struct {
		id       int64
		partID   string
		filename string
		sha256   string
		path     string
		at       int64
	}
	var existing []existingRow
	{
		rows, err := tx.Query(`SELECT id, part_id, filename, sha256,
			storage_path, downloaded_at FROM attachments WHERE message_id=?`, messageID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var row existingRow
			if err := rows.Scan(&row.id, &row.partID, &row.filename,
				&row.sha256, &row.path, &row.at); err != nil {
				_ = rows.Close()
				return err
			}
			existing = append(existing, row)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	// A nil set means the caller carried no attachment metadata;
	// only a non-nil set (possibly empty) reconciles.
	reconcile := attachments != nil
	keptParts := map[string]bool{}
	for _, meta := range attachments {
		if meta.PartID == "" {
			continue
		}
		keptParts[meta.PartID] = true
		if err := upsertAttachmentMeta(tx, messageID, meta); err != nil {
			return err
		}
	}
	// Adopt downloaded bytes from a stale row (same filename, part
	// renumbered) into a kept row that has none yet.
	for _, row := range existing {
		if !reconcile || row.path == "" || keptParts[row.partID] {
			continue
		}
		// Adopt only when exactly one kept part carries this filename;
		// same-named parts must not all inherit one file's bytes.
		matches := 0
		for _, meta := range attachments {
			if meta.PartID != "" && meta.Filename == row.filename {
				matches++
			}
		}
		if matches != 1 {
			continue
		}
		if _, err := tx.Exec(`UPDATE attachments SET sha256=?, storage_path=?,
			downloaded_at=? WHERE message_id=? AND filename=?
			AND part_id != '' AND storage_path=''`,
			row.sha256, row.path, row.at, messageID, row.filename); err != nil {
			return err
		}
	}
	// Delete rows the fetched set does not contain.
	for _, row := range existing {
		if !reconcile || keptParts[row.partID] {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM attachments WHERE id=?`, row.id); err != nil {
			return err
		}
	}
	if reconcile {
		if _, err := tx.Exec(`UPDATE messages SET has_attachments=? WHERE id=?`,
			boolToInt(len(keptParts) > 0), messageID); err != nil {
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
	rows, err := s.db.Query(fmt.Sprintf(`SELECT m.id, f.name, m.uid FROM messages m
		JOIN folders f ON f.id=m.folder_id
		LEFT JOIN message_bodies b ON b.message_id=m.id
		WHERE m.account_id=? AND (b.message_id IS NULL OR b.fetched_at=0
			OR b.body_version < %d)
		ORDER BY m.date_ms DESC, m.id DESC LIMIT ?`, currentBodyVersion),
		accountID, limit)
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
	Offset         int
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
	query := `SELECT ` + messageSummaryColumns + ` FROM messages m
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
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	query += ` ORDER BY m.date_ms DESC, m.id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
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

// AccountAttachmentPaths returns every content-addressed file an
// account references: downloaded attachments plus draft attachments.
// Collect before deleting/syncing the account, then delete the files
// AttachmentPathReferenced no longer reports (shared files survive).
func (s *Store) AccountAttachmentPaths(accountID int64) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(path string) {
		if path != "" && !seen[path] {
			seen[path] = true
			out = append(out, path)
		}
	}
	rows, err := s.db.Query(`SELECT DISTINCT a.storage_path FROM attachments a
		JOIN messages m ON m.id=a.message_id
		WHERE m.account_id=? AND a.storage_path != ''`, accountID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			_ = rows.Close()
			return nil, err
		}
		add(path)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	draftRows, err := s.db.Query(`SELECT attachments_json FROM drafts
		WHERE account_id=?`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = draftRows.Close() }()
	for draftRows.Next() {
		var raw string
		if err := draftRows.Scan(&raw); err != nil {
			return nil, err
		}
		var atts []DraftAttachment
		if json.Unmarshal([]byte(raw), &atts) == nil {
			for _, att := range atts {
				add(att.StoragePath)
			}
		}
	}
	return out, draftRows.Err()
}

// MessageAttachmentPaths returns one message's downloaded files.
func (s *Store) MessageAttachmentPaths(messageID int64) ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT storage_path FROM attachments
		WHERE message_id=? AND storage_path != ''`, messageID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		out = append(out, path)
	}
	return out, rows.Err()
}

// AttachmentPathReferenced reports whether any attachment row or draft
// still references a content-addressed file.
func (s *Store) AttachmentPathReferenced(path string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM attachments WHERE storage_path=?)
		+ (SELECT COUNT(*) FROM drafts WHERE attachments_json LIKE ?)`,
		path, `%"StoragePath":"`+path+`"%`).Scan(&n)
	return n > 0, err
}
