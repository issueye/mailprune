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
	// Unread/Total are the effective counts: the server's counts
	// once synced (they include older mail past the initial-fetch
	// cap), local row counts before the first sync.
	Unread int
	Total  int
	// ServerTotal/ServerUnread are the last server-reported counts;
	// UnsyncedOlder is how many older messages are not stored yet.
	ServerTotal   int
	ServerUnread  int
	UnsyncedOlder int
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
	// Attachments is filled by GetMessage (detail); list rows leave it
	// empty and rely on Message.HasAttachments.
	Attachments []Attachment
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
	row := s.db.QueryRow(`SELECT `+folderColumns+`
		FROM folders f WHERE f.account_id=? AND f.name=?`, accountID, name)
	return scanFolder(row)
}

func scanFolder(row interface{ Scan(...any) error }) (Folder, error) {
	var f Folder
	var delim string
	var selectable int
	var localUnread, localTotal int
	err := row.Scan(&f.ID, &f.AccountID, &f.Folder.Name, &delim, &f.Folder.Special,
		&selectable, &f.UIDValidity, &f.UIDNext, &f.LastSyncAt, &f.SyncState, &f.SyncError,
		&localUnread, &localTotal, &f.ServerTotal, &f.ServerUnread, &f.UnsyncedOlder)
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
	// Effective counts: server truth once a sync has reported it
	// (local rows may be only the newest slice), local rows before.
	if f.LastSyncAt > 0 {
		f.Unread, f.Total = f.ServerUnread, f.ServerTotal
	} else {
		f.Unread, f.Total = localUnread, localTotal
	}
	return f, nil
}

const folderColumns = `f.id, f.account_id, f.name, f.delimiter, f.special,
	f.selectable, f.uid_validity, f.uid_next, f.last_sync_at, f.sync_state, f.sync_error,
	(SELECT COUNT(*) FROM messages m WHERE m.folder_id=f.id AND m.seen=0),
	(SELECT COUNT(*) FROM messages m WHERE m.folder_id=f.id),
	f.server_total, f.server_unread, f.unsynced_older`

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
// for the unified view's folder list. Counts are the effective
// (server-reported once synced) per-folder counts, summed in Go so
// the initial-fetch cap never under-reports unread.
func (s *Store) UnifiedFolders() ([]Folder, error) {
	rows, err := s.db.Query(`SELECT ` + folderColumns + ` FROM folders f
		WHERE f.special != ''`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	bySpecial := map[mail.SpecialUse]*Folder{}
	for rows.Next() {
		f, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		agg, ok := bySpecial[f.Folder.Special]
		if !ok {
			agg = &Folder{Folder: mail.Folder{
				Name: string(f.Folder.Special), Special: f.Folder.Special, Selectable: true}}
			bySpecial[f.Folder.Special] = agg
		}
		agg.Unread += f.Unread
		agg.Total += f.Total
		agg.ServerTotal += f.ServerTotal
		agg.ServerUnread += f.ServerUnread
		agg.UnsyncedOlder += f.UnsyncedOlder
		if f.LastSyncAt > agg.LastSyncAt {
			agg.LastSyncAt = f.LastSyncAt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	order := []mail.SpecialUse{mail.SpecialInbox, mail.SpecialSent, mail.SpecialDrafts,
		mail.SpecialArchive, mail.SpecialJunk, mail.SpecialTrash}
	out := []Folder{}
	for _, special := range order {
		if f, ok := bySpecial[special]; ok {
			out = append(out, *f)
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
		COALESCE((SELECT MAX(m.uid) FROM messages m WHERE m.folder_id=f.id), 0),
		COALESCE((SELECT MIN(m.uid) FROM messages m WHERE m.folder_id=f.id), 0),
		(SELECT COUNT(*) FROM messages m WHERE m.folder_id=f.id),
		f.last_sync_at
		FROM folders f WHERE f.account_id=?`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]mail.FolderCursor{}
	for rows.Next() {
		var name string
		var cursor mail.FolderCursor
		var lastSyncAt int64
		if err := rows.Scan(&name, &cursor.UIDValidity, &cursor.MaxUID,
			&cursor.MinUID, &cursor.Stored, &lastSyncAt); err != nil {
			return nil, err
		}
		cursor.Synced = lastSyncAt > 0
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

	// UIDValidity change: the folder was recreated and UIDs now name
	// different messages. Every stored row for the folder is stale —
	// bodies, attachments and FTS included — and must go before the
	// new envelopes land, or a new message would inherit the old
	// message's body under the same UID. Queued ops against the old
	// validity can never replay; park them as conflicts.
	var storedValidity uint32
	var folderName string
	_ = tx.QueryRow(`SELECT name, uid_validity FROM folders WHERE id=?`,
		folderID).Scan(&folderName, &storedValidity)
	validityChanged := storedValidity != 0 && sync.UIDValidity != 0 &&
		storedValidity != sync.UIDValidity
	if validityChanged {
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE rowid IN
			(SELECT id FROM messages WHERE folder_id=?)`, folderID); err != nil {
			return fmt.Errorf("store: validity reset index: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE folder_id=?`, folderID); err != nil {
			return fmt.Errorf("store: validity reset: %w", err)
		}
		if _, err := tx.Exec(`UPDATE pending_ops SET state='conflict',
			last_error='文件夹已重建（UIDValidity 变化），本地操作无法对应到服务器邮件',
			updated_at=? WHERE account_id=? AND folder_name=? AND state='pending'
			AND uid_validity != 0 AND uid_validity != ?`,
			time.Now().UnixMilli(), accountID, folderName, sync.UIDValidity); err != nil {
			return fmt.Errorf("store: validity reset ops: %w", err)
		}
	}

	// Offline write-back guard: unreplayed local operations win over
	// server reconciliation. Pending flag ops override server flags;
	// pending move/delete/archive/purge keep the message out of this
	// folder even though the server still lists it here. Conflicted
	// ops guard too — dismissing the conflict is what hands truth
	// back to the server.
	suppressed := map[uint32]bool{}
	seenOverride := map[uint32]bool{}
	flaggedOverride := map[uint32]bool{}
	{
		rows, err := tx.Query(`SELECT op, uid, uid_validity FROM pending_ops
			WHERE account_id=? AND folder_name=? ORDER BY id`, accountID, folderName)
		if err != nil {
			return err
		}
		for rows.Next() {
			var kind mail.OpKind
			var uid uint32
			var opValidity uint32
			if err := rows.Scan(&kind, &uid, &opValidity); err != nil {
				_ = rows.Close()
				return err
			}
			if opValidity != 0 && sync.UIDValidity != 0 &&
				opValidity != sync.UIDValidity {
				continue // queued against a previous folder incarnation
			}
			switch kind {
			case mail.OpMarkSeen:
				seenOverride[uid] = true
			case mail.OpMarkUnseen:
				seenOverride[uid] = false
			case mail.OpFlag:
				flaggedOverride[uid] = true
			case mail.OpUnflag:
				flaggedOverride[uid] = false
			default:
				suppressed[uid] = true
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}

	for _, m := range sync.New {
		if suppressed[m.UID] {
			continue
		}
		if seen, ok := seenOverride[m.UID]; ok {
			m.Seen = seen
		}
		if flagged, ok := flaggedOverride[m.UID]; ok {
			m.Flagged = flagged
		}
		// Envelope + structure only: body_text stays empty, the body
		// lands in message_bodies when fetched. On conflict the stored
		// body/snippet are preserved (a UIDValidity refetch must not
		// blank already-read mail).
		res, err := tx.Exec(`INSERT INTO messages
			(account_id, folder_id, uid, message_id, subject, from_name, from_addr,
			 reply_to_name, reply_to_addr, to_addrs, cc_addrs, bcc_addrs,
			 references_hdr, date_ms, snippet, body_text,
			 remote_images, seen, flagged, has_attachments, size, attachments_json)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', 0, ?, ?, ?, ?, '[]')
			ON CONFLICT(folder_id, uid) DO UPDATE SET
				message_id=excluded.message_id, subject=excluded.subject,
				from_name=excluded.from_name, from_addr=excluded.from_addr,
				reply_to_name=excluded.reply_to_name,
				reply_to_addr=excluded.reply_to_addr,
				to_addrs=excluded.to_addrs, cc_addrs=excluded.cc_addrs,
				bcc_addrs=CASE WHEN excluded.bcc_addrs != ''
					THEN excluded.bcc_addrs ELSE messages.bcc_addrs END,
				references_hdr=CASE WHEN excluded.references_hdr != ''
					THEN excluded.references_hdr ELSE messages.references_hdr END,
				date_ms=excluded.date_ms,
				seen=excluded.seen, flagged=excluded.flagged,
				has_attachments=excluded.has_attachments, size=excluded.size`,
			accountID, folderID, m.UID, m.MessageID, m.Subject, m.FromName, m.FromAddr,
			m.ReplyToName, m.ReplyToAddr, m.ToAddrs, m.CcAddrs, m.BccAddrs,
			m.References, m.DateUnixMilli, m.Snippet,
			boolToInt(m.Seen), boolToInt(m.Flagged), boolToInt(m.HasAttachments),
			m.Size)
		if err != nil {
			return fmt.Errorf("store: upsert message uid %d: %w", m.UID, err)
		}
		_ = res
		var messageID int64
		if err := tx.QueryRow(`SELECT id FROM messages WHERE folder_id=? AND uid=?`,
			folderID, m.UID).Scan(&messageID); err != nil {
			return err
		}
		for _, meta := range m.Attachments {
			if err := upsertAttachmentMeta(tx, messageID, meta); err != nil {
				return fmt.Errorf("store: attachment meta uid %d: %w", m.UID, err)
			}
		}
		// FTS row: insert once, then keep envelope columns fresh without
		// touching the indexed body.
		if _, err := tx.Exec(`INSERT INTO messages_fts
			(rowid, subject, from_name, from_addr, body)
			SELECT ?, ?, ?, ?, COALESCE((SELECT text_plain FROM message_bodies
				WHERE message_id=?), '')
			WHERE NOT EXISTS (SELECT 1 FROM messages_fts WHERE rowid=?)`,
			messageID, m.Subject, m.FromName, m.FromAddr, messageID, messageID); err != nil {
			return fmt.Errorf("store: index message uid %d: %w", m.UID, err)
		}
		if _, err := tx.Exec(`UPDATE messages_fts SET subject=?, from_name=?, from_addr=?
			WHERE rowid=?`, m.Subject, m.FromName, m.FromAddr, messageID); err != nil {
			return fmt.Errorf("store: index message uid %d: %w", m.UID, err)
		}
		// A body that arrived with the sync payload (tests, future
		// adapters) is stored through the same path as a fetch.
		if m.BodyFetched {
			links := []byte("[]")
			if _, err := tx.Exec(`INSERT INTO message_bodies
				(message_id, text_plain, text_html, remote_images, links_json, fetched_at, body_version)
				VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(message_id) DO UPDATE SET
					text_plain=excluded.text_plain, text_html=excluded.text_html,
					remote_images=excluded.remote_images,
					links_json=excluded.links_json, fetched_at=excluded.fetched_at,
					body_version=excluded.body_version`,
				messageID, m.BodyText, m.BodyHTML, boolToInt(m.RemoteImages), string(links),
				time.Now().UnixMilli(), currentBodyVersion); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE messages SET snippet=? WHERE id=?`,
				snippetOf(m.BodyText), messageID); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE messages_fts SET body=? WHERE rowid=?`,
				m.BodyText, messageID); err != nil {
				return err
			}
		}
	}

	present := make([]string, 0, len(sync.Present))
	for _, flag := range sync.Present {
		present = append(present, fmt.Sprintf("%d", flag.UID))
		if seen, ok := seenOverride[flag.UID]; ok {
			flag.Seen = seen
		}
		if flagged, ok := flaggedOverride[flag.UID]; ok {
			flag.Flagged = flagged
		}
		if _, err := tx.Exec(`UPDATE messages SET seen=?, flagged=?
			WHERE folder_id=? AND uid=?`,
			boolToInt(flag.Seen), boolToInt(flag.Flagged), folderID, flag.UID); err != nil {
			return fmt.Errorf("store: update flags uid %d: %w", flag.UID, err)
		}
	}
	// A partial present set (a later envelope batch) deletes
	// nothing: absence there means "not in this batch", not gone.
	if sync.PresentPartial {
		// fall through to the counts stamp below
	} else if len(present) == 0 {
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE rowid IN
			(SELECT id FROM messages WHERE folder_id=?)`, folderID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE folder_id=?`, folderID); err != nil {
			return err
		}
	} else {
		// UIDs are integers from the protocol layer; inlining the list is
		// safe and avoids a variable-length placeholder dance.
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE rowid IN
			(SELECT id FROM messages WHERE folder_id=? AND uid NOT IN (`+
			strings.Join(present, ",")+`))`, folderID); err != nil {
			return fmt.Errorf("store: delete vanished index: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE folder_id=? AND uid NOT IN (`+
			strings.Join(present, ",")+`)`, folderID); err != nil {
			return fmt.Errorf("store: delete vanished: %w", err)
		}
	}

	// Server counts: a complete present set is authoritative (derive
	// from it when the adapter did not count); a partial batch only
	// updates counts when it carries them, never zeroes them.
	serverTotal, serverUnread, unsyncedOlder := sync.ServerTotal, sync.ServerUnread, sync.UnsyncedOlder
	countsKnown := serverTotal > 0 || !sync.PresentPartial
	if !sync.PresentPartial && serverTotal == 0 {
		serverTotal = len(sync.Present)
		serverUnread = 0
		for _, flag := range sync.Present {
			seen := flag.Seen
			if override, ok := seenOverride[flag.UID]; ok {
				seen = override
			}
			if !seen && !suppressed[flag.UID] {
				serverUnread++
			}
		}
	}
	if countsKnown {
		if _, err := tx.Exec(`UPDATE folders SET
			uid_validity=CASE WHEN ? != 0 THEN ? ELSE uid_validity END,
			uid_next=CASE WHEN ? != 0 THEN ? ELSE uid_next END,
			last_sync_at=?, sync_state='ok', sync_error='',
			server_total=?, server_unread=?, unsynced_older=? WHERE id=?`,
			sync.UIDValidity, sync.UIDValidity, sync.UIDNext, sync.UIDNext,
			time.Now().UnixMilli(), serverTotal, serverUnread, unsyncedOlder, folderID); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(`UPDATE folders SET
			uid_validity=CASE WHEN ? != 0 THEN ? ELSE uid_validity END,
			uid_next=CASE WHEN ? != 0 THEN ? ELSE uid_next END,
			last_sync_at=?, sync_state='ok', sync_error='' WHERE id=?`,
			sync.UIDValidity, sync.UIDValidity, sync.UIDNext, sync.UIDNext,
			time.Now().UnixMilli(), folderID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// messageColumns expects joins: accounts a, folders f, and
// LEFT JOIN message_bodies b ON b.message_id=m.id. The detail form
// carries the full body text and links; the summary form (list and
// search) deliberately selects empty placeholders for both, so
// rendering 200 rows never loads 200 bodies into memory — the
// detail pane fetches the one body it shows via GetMessage.
// BodyFetched/remote-image flags still ride along in summaries.
const messageDetailColumns = `m.id, m.account_id, a.email, m.folder_id, f.name, f.special,
	m.uid, m.message_id, m.subject, m.from_name, m.from_addr,
	m.reply_to_name, m.reply_to_addr, m.to_addrs,
	m.cc_addrs, m.bcc_addrs, m.references_hdr, m.date_ms, m.snippet, COALESCE(b.text_plain, ''), COALESCE(b.text_html, ''), COALESCE(b.fetched_at, 0), COALESCE(b.body_version, 0),
	COALESCE(b.remote_images, 0), COALESCE(b.images_allowed, 0),
	COALESCE(b.links_json, '[]'), m.seen, m.flagged,
	m.has_attachments, m.size`

const messageSummaryColumns = `m.id, m.account_id, a.email, m.folder_id, f.name, f.special,
	m.uid, m.message_id, m.subject, m.from_name, m.from_addr,
	m.reply_to_name, m.reply_to_addr, m.to_addrs,
	m.cc_addrs, m.bcc_addrs, m.references_hdr, m.date_ms, m.snippet, '', '', COALESCE(b.fetched_at, 0), COALESCE(b.body_version, 0),
	COALESCE(b.remote_images, 0), COALESCE(b.images_allowed, 0),
	'[]', m.seen, m.flagged,
	m.has_attachments, m.size`

func scanMessage(row interface{ Scan(...any) error }) (Message, error) {
	var m Message
	var remote, allowed, seen, flagged, hasAtt int
	var fetchedAt int64
	var bodyVersion int
	var links string
	err := row.Scan(&m.ID, &m.AccountID, &m.AccountEmail, &m.FolderID, &m.FolderName,
		&m.FolderSpecial, &m.Message.UID, &m.Message.MessageID, &m.Message.Subject,
		&m.Message.FromName, &m.Message.FromAddr,
		&m.Message.ReplyToName, &m.Message.ReplyToAddr, &m.Message.ToAddrs,
		&m.Message.CcAddrs, &m.Message.BccAddrs, &m.Message.References, &m.Message.DateUnixMilli, &m.Message.Snippet, &m.Message.BodyText, &m.Message.BodyHTML,
		&fetchedAt, &bodyVersion, &remote, &allowed, &links, &seen, &flagged, &hasAtt,
		&m.Message.Size)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	if err != nil {
		return Message{}, err
	}
	m.Message.BodyFetched = fetchedAt != 0 && bodyVersion >= currentBodyVersion
	m.Message.RemoteImages = remote != 0
	m.Message.ImagesAllowed = allowed != 0
	m.Message.Seen = seen != 0
	m.Message.Flagged = flagged != 0
	m.Message.HasAttachments = hasAtt != 0
	_ = json.Unmarshal([]byte(links), &m.Message.Links)
	return m, nil
}

// ListMessages returns newest first. accountID 0 means the unified view
// filtered by special use; otherwise folderID selects one folder.
func (s *Store) ListMessages(accountID, folderID int64, special mail.SpecialUse, limit int) ([]Message, error) {
	return s.ListMessagesPage(accountID, folderID, special, limit, 0)
}

// ListMessagesPage is ListMessages with an offset, for load-more
// pagination past the first page.
func (s *Store) ListMessagesPage(accountID, folderID int64, special mail.SpecialUse, limit, offset int) ([]Message, error) {
	if limit <= 0 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	query := `SELECT ` + messageSummaryColumns + ` FROM messages m
		JOIN accounts a ON a.id=m.account_id
		JOIN folders f ON f.id=m.folder_id
		LEFT JOIN message_bodies b ON b.message_id=m.id WHERE `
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
	query += ` ORDER BY m.date_ms DESC, m.id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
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

// GetMessage returns one message with body and attachment rows for the
// detail pane.
func (s *Store) GetMessage(id int64) (Message, error) {
	m, err := scanMessage(s.db.QueryRow(`SELECT `+messageDetailColumns+` FROM messages m
		JOIN accounts a ON a.id=m.account_id
		JOIN folders f ON f.id=m.folder_id
		LEFT JOIN message_bodies b ON b.message_id=m.id WHERE m.id=?`, id))
	if err != nil {
		return Message{}, err
	}
	attachments, err := s.Attachments(id)
	if err != nil {
		return Message{}, err
	}
	m.Attachments = attachments
	for _, att := range attachments {
		m.Message.Attachments = append(m.Message.Attachments, att.Meta)
	}
	return m, nil
}

// GetMessageSummary returns one message without its body text or
// links (summary columns), for paths that only need identity and
// envelope — queueing an operation, checking a folder — and must
// not drag the body along.
func (s *Store) GetMessageSummary(id int64) (Message, error) {
	return scanMessage(s.db.QueryRow(`SELECT `+messageSummaryColumns+` FROM messages m
		JOIN accounts a ON a.id=m.account_id
		JOIN folders f ON f.id=m.folder_id
		LEFT JOIN message_bodies b ON b.message_id=m.id WHERE m.id=?`, id))
}

// UnreadByAccount returns inbox unread counts keyed by account id,
// using the server-reported count once synced so older unsynced
// mail is not under-reported.
func (s *Store) UnreadByAccount() (map[int64]int, error) {
	rows, err := s.db.Query(`SELECT ` + folderColumns + ` FROM folders f
		WHERE f.special='inbox'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]int{}
	for rows.Next() {
		f, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		out[f.AccountID] += f.Unread
	}
	return out, rows.Err()
}

// PruneFolders deletes stored folders the server no longer lists
// (deleted or renamed there), with their messages, bodies, attachment
// rows and FTS entries, so neither the folder list nor the unified
// view keeps ghosts. Queued ops against a pruned folder park as
// conflicts. keep is the set of folder names from a complete,
// successful LIST; callers must not prune on a partial result.
func (s *Store) PruneFolders(accountID int64, keep map[string]bool) error {
	rows, err := s.db.Query(`SELECT id, name FROM folders WHERE account_id=?`, accountID)
	if err != nil {
		return err
	}
	type staleFolder struct {
		id   int64
		name string
	}
	var stale []staleFolder
	for rows.Next() {
		var f staleFolder
		if err := rows.Scan(&f.id, &f.name); err != nil {
			_ = rows.Close()
			return err
		}
		if !keep[f.name] {
			stale = append(stale, f)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(stale) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, f := range stale {
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE rowid IN
			(SELECT id FROM messages WHERE folder_id=?)`, f.id); err != nil {
			return fmt.Errorf("store: prune folder index: %w", err)
		}
		if _, err := tx.Exec(`UPDATE pending_ops SET state='conflict',
			last_error='文件夹已在服务器删除或改名，本地操作无法回放', updated_at=?
			WHERE account_id=? AND folder_name=? AND state='pending'`,
			time.Now().UnixMilli(), accountID, f.name); err != nil {
			return fmt.Errorf("store: prune folder ops: %w", err)
		}
		// Messages/bodies/attachments cascade from the folder row.
		if _, err := tx.Exec(`DELETE FROM folders WHERE id=?`, f.id); err != nil {
			return fmt.Errorf("store: prune folder: %w", err)
		}
	}
	return tx.Commit()
}
