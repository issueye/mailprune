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

// Folder is one stored folder with sync state and counts.
type Folder struct {
	ID          int64
	AccountID   int64
	Folder      mail.Folder
	UIDValidity uint32
	UIDNext     uint32
	LastSyncAt  int64
	SyncState   string // never | syncing | ok | failed
	SyncError   string
	Unread      int
	Total       int
}

// Message is one stored message with its account/folder identity, which
// the unified views need to label where it came from.
type Message struct {
	ID            int64
	AccountID     int64
	AccountEmail  string
	FolderID      int64
	FolderName    string
	FolderSpecial mail.SpecialUse
	Message       mail.Message
}

// UpsertFolder creates or refreshes a folder row, returning it.
func (s *Store) UpsertFolder(accountID int64, folder mail.Folder) (Folder, error) {
	delim := ""
	if folder.Delimiter != 0 {
		delim = string(folder.Delimiter)
	}
	_, err := s.db.Exec(`INSERT INTO folders (account_id, name, delimiter, special, selectable)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(account_id, name) DO UPDATE SET
			delimiter=excluded.delimiter, special=excluded.special, selectable=excluded.selectable`,
		accountID, folder.Name, delim, folder.Special, boolToInt(folder.Selectable))
	if err != nil {
		return Folder{}, fmt.Errorf("store: upsert folder: %w", err)
	}
	return s.folderByName(accountID, folder.Name)
}

func (s *Store) folderByName(accountID int64, name string) (Folder, error) {
	row := s.db.QueryRow(`SELECT f.id, f.account_id, f.name, f.delimiter, f.special,
		f.selectable, f.uid_validity, f.uid_next, f.last_sync_at, f.sync_state, f.sync_error,
		(SELECT COUNT(*) FROM messages m WHERE m.folder_id=f.id AND m.seen=0),
		(SELECT COUNT(*) FROM messages m WHERE m.folder_id=f.id)
		FROM folders f WHERE f.account_id=? AND f.name=?`, accountID, name)
	return scanFolder(row)
}

func scanFolder(row interface{ Scan(...any) error }) (Folder, error) {
	var f Folder
	var delim string
	var selectable int
	err := row.Scan(&f.ID, &f.AccountID, &f.Folder.Name, &delim, &f.Folder.Special,
		&selectable, &f.UIDValidity, &f.UIDNext, &f.LastSyncAt, &f.SyncState, &f.SyncError,
		&f.Unread, &f.Total)
	if errors.Is(err, sql.ErrNoRows) {
		return Folder{}, ErrNotFound
	}
	if err != nil {
		return Folder{}, err
	}
	if delim != "" {
		f.Folder.Delimiter = []rune(delim)[0]
	}
	f.Folder.Selectable = selectable != 0
	return f, nil
}

const folderColumns = `f.id, f.account_id, f.name, f.delimiter, f.special,
	f.selectable, f.uid_validity, f.uid_next, f.last_sync_at, f.sync_state, f.sync_error,
	(SELECT COUNT(*) FROM messages m WHERE m.folder_id=f.id AND m.seen=0),
	(SELECT COUNT(*) FROM messages m WHERE m.folder_id=f.id)`

// ListFolders returns an account's folders, inbox first then by name.
func (s *Store) ListFolders(accountID int64) ([]Folder, error) {
	rows, err := s.db.Query(`SELECT `+folderColumns+` FROM folders f
		WHERE f.account_id=? ORDER BY (f.special='inbox') DESC, f.name`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Folder{}
	for rows.Next() {
		f, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// UnifiedFolders aggregates folder counts by special use across accounts
// for the unified view's folder list.
func (s *Store) UnifiedFolders() ([]Folder, error) {
	rows, err := s.db.Query(`SELECT f.special,
		(SELECT COUNT(*) FROM messages m JOIN folders mf ON mf.id=m.folder_id
			WHERE mf.special=f.special AND m.seen=0),
		(SELECT COUNT(*) FROM messages m JOIN folders mf ON mf.id=m.folder_id
			WHERE mf.special=f.special)
		FROM folders f WHERE f.special != '' GROUP BY f.special`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	bySpecial := map[mail.SpecialUse]Folder{}
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.Folder.Special, &f.Unread, &f.Total); err != nil {
			return nil, err
		}
		f.Folder.Name = string(f.Folder.Special)
		f.Folder.Selectable = true
		bySpecial[f.Folder.Special] = f
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	order := []mail.SpecialUse{mail.SpecialInbox, mail.SpecialSent, mail.SpecialDrafts,
		mail.SpecialArchive, mail.SpecialJunk, mail.SpecialTrash}
	out := []Folder{}
	for _, special := range order {
		if f, ok := bySpecial[special]; ok {
			out = append(out, f)
		} else if special == mail.SpecialInbox {
			out = append(out, Folder{Folder: mail.Folder{
				Name: string(special), Special: special, Selectable: true}})
		}
	}
	return out, nil
}

// FolderCursors returns what sync already knows per folder name.
func (s *Store) FolderCursors(accountID int64) (map[string]mail.FolderCursor, error) {
	rows, err := s.db.Query(`SELECT f.name, f.uid_validity,
		COALESCE((SELECT MAX(m.uid) FROM messages m WHERE m.folder_id=f.id), 0)
		FROM folders f WHERE f.account_id=?`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]mail.FolderCursor{}
	for rows.Next() {
		var name string
		var cursor mail.FolderCursor
		if err := rows.Scan(&name, &cursor.UIDValidity, &cursor.MaxUID); err != nil {
			return nil, err
		}
		out[name] = cursor
	}
	return out, rows.Err()
}

// SetFolderSyncState records sync progress honestly: failed stays failed
// with its error until a sync actually succeeds.
func (s *Store) SetFolderSyncState(folderID int64, state, syncErr string) error {
	_, err := s.db.Exec(`UPDATE folders SET sync_state=?, sync_error=? WHERE id=?`,
		state, syncErr, folderID)
	return err
}

// ApplyFolderSync reconciles one folder in a transaction: new messages
// upserted, flags refreshed for present UIDs, vanished UIDs deleted
// (server-side expunge), folder sync state stamped ok.
func (s *Store) ApplyFolderSync(accountID, folderID int64, sync mail.FolderSync) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, m := range sync.New {
		attachments, _ := json.Marshal(m.Attachments)
		if m.Attachments == nil {
			attachments = []byte("[]")
		}
		_, err := tx.Exec(`INSERT INTO messages
			(account_id, folder_id, uid, message_id, subject, from_name, from_addr,
			 to_addrs, date_ms, snippet, body_text, remote_images, seen, flagged,
			 has_attachments, size, attachments_json)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(folder_id, uid) DO UPDATE SET
				message_id=excluded.message_id, subject=excluded.subject,
				from_name=excluded.from_name, from_addr=excluded.from_addr,
				to_addrs=excluded.to_addrs, date_ms=excluded.date_ms,
				snippet=excluded.snippet, body_text=excluded.body_text,
				remote_images=excluded.remote_images, seen=excluded.seen,
				flagged=excluded.flagged, has_attachments=excluded.has_attachments,
				size=excluded.size, attachments_json=excluded.attachments_json`,
			accountID, folderID, m.UID, m.MessageID, m.Subject, m.FromName, m.FromAddr,
			m.ToAddrs, m.DateUnixMilli, m.Snippet, m.BodyText, boolToInt(m.RemoteImages),
			boolToInt(m.Seen), boolToInt(m.Flagged), boolToInt(m.HasAttachments),
			m.Size, string(attachments))
		if err != nil {
			return fmt.Errorf("store: upsert message uid %d: %w", m.UID, err)
		}
	}

	present := make([]string, 0, len(sync.Present))
	for _, flag := range sync.Present {
		present = append(present, fmt.Sprintf("%d", flag.UID))
		if _, err := tx.Exec(`UPDATE messages SET seen=?, flagged=?
			WHERE folder_id=? AND uid=?`,
			boolToInt(flag.Seen), boolToInt(flag.Flagged), folderID, flag.UID); err != nil {
			return fmt.Errorf("store: update flags uid %d: %w", flag.UID, err)
		}
	}
	if len(present) == 0 {
		if _, err := tx.Exec(`DELETE FROM messages WHERE folder_id=?`, folderID); err != nil {
			return err
		}
	} else {
		// UIDs are integers from the protocol layer; inlining the list is
		// safe and avoids a variable-length placeholder dance.
		if _, err := tx.Exec(`DELETE FROM messages WHERE folder_id=? AND uid NOT IN (`+
			strings.Join(present, ",")+`)`, folderID); err != nil {
			return fmt.Errorf("store: delete vanished: %w", err)
		}
	}

	if _, err := tx.Exec(`UPDATE folders SET uid_validity=?, uid_next=?,
		last_sync_at=?, sync_state='ok', sync_error='' WHERE id=?`,
		sync.UIDValidity, sync.UIDNext, time.Now().UnixMilli(), folderID); err != nil {
		return err
	}
	return tx.Commit()
}

const messageColumns = `m.id, m.account_id, a.email, m.folder_id, f.name, f.special,
	m.uid, m.message_id, m.subject, m.from_name, m.from_addr, m.to_addrs,
	m.date_ms, m.snippet, m.body_text, m.remote_images, m.seen, m.flagged,
	m.has_attachments, m.size, m.attachments_json`

func scanMessage(row interface{ Scan(...any) error }) (Message, error) {
	var m Message
	var remote, seen, flagged, hasAtt int
	var attachments string
	err := row.Scan(&m.ID, &m.AccountID, &m.AccountEmail, &m.FolderID, &m.FolderName,
		&m.FolderSpecial, &m.Message.UID, &m.Message.MessageID, &m.Message.Subject,
		&m.Message.FromName, &m.Message.FromAddr, &m.Message.ToAddrs,
		&m.Message.DateUnixMilli, &m.Message.Snippet, &m.Message.BodyText,
		&remote, &seen, &flagged, &hasAtt, &m.Message.Size, &attachments)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	if err != nil {
		return Message{}, err
	}
	m.Message.RemoteImages = remote != 0
	m.Message.Seen = seen != 0
	m.Message.Flagged = flagged != 0
	m.Message.HasAttachments = hasAtt != 0
	_ = json.Unmarshal([]byte(attachments), &m.Message.Attachments)
	return m, nil
}

// ListMessages returns newest first. accountID 0 means the unified view
// filtered by special use; otherwise folderID selects one folder.
func (s *Store) ListMessages(accountID, folderID int64, special mail.SpecialUse, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 200
	}
	query := `SELECT ` + messageColumns + ` FROM messages m
		JOIN accounts a ON a.id=m.account_id
		JOIN folders f ON f.id=m.folder_id WHERE `
	var args []any
	if accountID == 0 {
		if special == "" {
			special = mail.SpecialInbox
		}
		query += `f.special=?`
		args = append(args, special)
	} else {
		query += `m.account_id=? AND m.folder_id=?`
		args = append(args, accountID, folderID)
	}
	query += ` ORDER BY m.date_ms DESC, m.id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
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

// GetMessage returns one message with body for the detail pane.
func (s *Store) GetMessage(id int64) (Message, error) {
	return scanMessage(s.db.QueryRow(`SELECT `+messageColumns+` FROM messages m
		JOIN accounts a ON a.id=m.account_id
		JOIN folders f ON f.id=m.folder_id WHERE m.id=?`, id))
}

// UnreadByAccount returns inbox unread counts keyed by account id.
func (s *Store) UnreadByAccount() (map[int64]int, error) {
	rows, err := s.db.Query(`SELECT m.account_id, COUNT(*) FROM messages m
		JOIN folders f ON f.id=m.folder_id
		WHERE f.special='inbox' AND m.seen=0 GROUP BY m.account_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}
