package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	gomail "github.com/emersion/go-message/mail"

	"github.com/learningdog1/mailprune/internal/mail"
)

// Syncer is the read-sync side of an adapter: incremental folder sync
// plus an IDLE watch. The mailbox engine owns scheduling and storage;
// the adapter owns the wire.
type Syncer interface {
	Sync(ctx context.Context, settings mail.Settings, secret string,
		cursors map[string]mail.FolderCursor) (mail.SyncResult, error)
	// Watch blocks in IDLE on the inbox until the server reports a
	// change (notify called, returns nil), ctx ends, or IDLE is
	// unsupported (ErrIdleUnsupported; caller polls instead).
	Watch(ctx context.Context, settings mail.Settings, secret string, notify func()) error
}

// ErrIdleUnsupported means the server does not advertise IDLE.
var ErrIdleUnsupported = errors.New("provider: IDLE not supported")

// maxInitialFetch caps a first sync (or UIDValidity reset) to the newest
// messages per folder; older mail stays on the server for later phases.
const maxInitialFetch = 500

// Sync implements Syncer: LIST, then per selectable folder EXAMINE,
// present-UID/flag reconciliation, and body fetch for new UIDs only.
func (g *Generic) Sync(ctx context.Context, settings mail.Settings, secret string,
	cursors map[string]mail.FolderCursor) (mail.SyncResult, error) {
	client, s, err := g.dialIMAP(ctx, settings, secret, nil)
	if err != nil {
		return mail.SyncResult{}, err
	}
	defer s.close()
	defer func() { _ = client.Close() }()
	defer func() { _ = client.Logout().Wait() }()

	listed, err := client.List("", "*", nil).Collect()
	if err != nil {
		return mail.SyncResult{}, fmt.Errorf("IMAP 文件夹列表失败: %w", err)
	}
	var result mail.SyncResult
	for _, data := range listed {
		folder := mail.Folder{
			Name:       data.Mailbox,
			Delimiter:  data.Delim,
			Special:    specialUse(data),
			Selectable: !hasAttr(data, imap.MailboxAttrNoSelect),
		}
		if !folder.Selectable {
			continue
		}
		folderSync, err := g.syncFolder(client, folder, cursors[folder.Name])
		if err != nil {
			return mail.SyncResult{}, err
		}
		result.Folders = append(result.Folders, folderSync)
	}
	return result, nil
}

func (g *Generic) syncFolder(client *imapclient.Client, folder mail.Folder,
	cursor mail.FolderCursor) (mail.FolderSync, error) {
	out := mail.FolderSync{Folder: folder}
	sel, err := client.Select(folder.Name, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return out, fmt.Errorf("IMAP 打开文件夹 %s 失败: %w", folder.Name, err)
	}
	out.UIDValidity = sel.UIDValidity
	out.UIDNext = uint32(sel.UIDNext)
	if sel.NumMessages == 0 {
		return out, nil
	}

	// Present set + flags for every message: cheap, and it is what makes
	// deletions and read-state changes reconcile.
	seqSet := imap.SeqSet{}
	seqSet.AddRange(1, 0)
	flagged, err := client.Fetch(seqSet, &imap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil {
		return out, fmt.Errorf("IMAP 同步 %s 标志失败: %w", folder.Name, err)
	}
	present := map[uint32]mail.FlagState{}
	for _, buf := range flagged {
		state := mail.FlagState{UID: uint32(buf.UID)}
		for _, flag := range buf.Flags {
			switch flag {
			case imap.FlagSeen:
				state.Seen = true
			case imap.FlagFlagged:
				state.Flagged = true
			}
		}
		present[state.UID] = state
		out.Present = append(out.Present, state)
	}

	// New UIDs: everything on first sync / validity reset (capped to the
	// newest), otherwise only past the stored maximum.
	fresh := cursor.UIDValidity == 0 || cursor.UIDValidity != sel.UIDValidity
	var newUIDs []uint32
	for uid := range present {
		if fresh || uid > cursor.MaxUID {
			newUIDs = append(newUIDs, uid)
		}
	}
	sort.Slice(newUIDs, func(i, j int) bool { return newUIDs[i] < newUIDs[j] })
	if fresh && len(newUIDs) > maxInitialFetch {
		newUIDs = newUIDs[len(newUIDs)-maxInitialFetch:]
	}
	if len(newUIDs) == 0 {
		return out, nil
	}

	uidSet := imap.UIDSet{}
	for _, uid := range newUIDs {
		uidSet.AddNum(imap.UID(uid))
	}
	buffers, err := client.Fetch(uidSet, &imap.FetchOptions{
		UID: true, Flags: true, Envelope: true, InternalDate: true, RFC822Size: true,
		BodySection: []*imap.FetchItemBodySection{{Peek: true}},
	}).Collect()
	if err != nil {
		return out, fmt.Errorf("IMAP 拉取 %s 新邮件失败: %w", folder.Name, err)
	}
	for _, buf := range buffers {
		out.New = append(out.New, messageFromBuffer(buf, present[uint32(buf.UID)]))
	}
	sort.Slice(out.New, func(i, j int) bool { return out.New[i].UID < out.New[j].UID })
	return out, nil
}

func messageFromBuffer(buf *imapclient.FetchMessageBuffer, flags mail.FlagState) mail.Message {
	m := mail.Message{
		UID:     uint32(buf.UID),
		Seen:    flags.Seen,
		Flagged: flags.Flagged,
		Size:    buf.RFC822Size,
	}
	if env := buf.Envelope; env != nil {
		m.MessageID = env.MessageID
		m.Subject = env.Subject
		if !env.Date.IsZero() {
			m.DateUnixMilli = env.Date.UnixMilli()
		}
		if len(env.From) > 0 {
			m.FromName = env.From[0].Name
			m.FromAddr = env.From[0].Addr()
		}
		var to []string
		for _, addr := range env.To {
			if a := addr.Addr(); a != "" {
				to = append(to, a)
			}
		}
		m.ToAddrs = strings.Join(to, ", ")
	}
	if m.DateUnixMilli == 0 && !buf.InternalDate.IsZero() {
		m.DateUnixMilli = buf.InternalDate.UnixMilli()
	}
	var raw []byte
	for _, section := range buf.BodySection {
		raw = append(raw, section.Bytes...)
	}
	if len(raw) > 0 {
		parseBody(&m, raw)
	}
	m.Snippet = snippetOf(m.BodyText)
	return m
}

// parseBody extracts plain text (HTML converted, remote images flagged,
// never loaded) and attachment metadata from a raw message.
func parseBody(m *mail.Message, raw []byte) {
	reader, err := gomail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		// Malformed MIME: keep whatever follows the header block.
		if _, body, ok := strings.Cut(string(raw), "\r\n\r\n"); ok {
			m.BodyText = strings.TrimSpace(body)
		}
		return
	}
	var textParts, htmlParts []string
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		switch header := part.Header.(type) {
		case *gomail.InlineHeader:
			contentType, _, _ := header.ContentType()
			body, _ := io.ReadAll(io.LimitReader(part.Body, 2<<20))
			switch {
			case strings.HasPrefix(contentType, "text/plain"):
				textParts = append(textParts, string(body))
			case strings.HasPrefix(contentType, "text/html"):
				htmlParts = append(htmlParts, string(body))
			}
		case *gomail.AttachmentHeader:
			filename, _ := header.Filename()
			contentType, _, _ := header.ContentType()
			size, _ := io.Copy(io.Discard, part.Body)
			m.Attachments = append(m.Attachments, mail.Attachment{
				Filename: filename, MimeType: contentType, Size: size,
			})
		}
	}
	m.HasAttachments = len(m.Attachments) > 0
	if len(textParts) > 0 {
		m.BodyText = strings.TrimSpace(strings.Join(textParts, "\n"))
	} else if len(htmlParts) > 0 {
		joined := strings.Join(htmlParts, "\n")
		m.RemoteImages = remoteImageRe.MatchString(joined)
		m.BodyText = htmlToText(joined)
	}
}

var (
	remoteImageRe = regexp.MustCompile(`(?i)<img[^>]+src\s*=\s*["']https?://`)
	scriptStyleRe = regexp.MustCompile(`(?is)<(script|style)[^>]*>.*?</(script|style)>`)
	breakRe       = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|tr|li|h[1-6])>`)
	tagRe         = regexp.MustCompile(`<[^>]+>`)
	blankLinesRe  = regexp.MustCompile(`\n{3,}`)
)

// htmlToText is a deliberately small converter: enough to read the mail,
// with no rendering surface for tracking pixels or scripts.
func htmlToText(s string) string {
	s = scriptStyleRe.ReplaceAllString(s, "")
	s = breakRe.ReplaceAllString(s, "\n")
	s = tagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return strings.TrimSpace(blankLinesRe.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

func snippetOf(body string) string {
	flat := strings.Join(strings.Fields(body), " ")
	runes := []rune(flat)
	if len(runes) > 120 {
		return string(runes[:120]) + "…"
	}
	return flat
}

// Watch implements Syncer via IDLE on INBOX.
func (g *Generic) Watch(ctx context.Context, settings mail.Settings, secret string, notify func()) error {
	changed := make(chan struct{}, 1)
	poke := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	handler := &imapclient.UnilateralDataHandler{
		Mailbox: func(data *imapclient.UnilateralDataMailbox) { poke() },
		Expunge: func(seqNum uint32) { poke() },
		Fetch:   func(msg *imapclient.FetchMessageData) { poke() },
	}
	client, s, err := g.dialIMAPBounded(ctx, settings, secret, handler, false)
	if err != nil {
		return err
	}
	defer s.close()
	defer func() { _ = client.Close() }()
	if !client.Caps().Has(imap.CapIdle) {
		return ErrIdleUnsupported
	}
	if _, err := client.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return fmt.Errorf("IMAP 打开收件箱失败: %w", err)
	}
	idle, err := client.Idle()
	if err != nil {
		return fmt.Errorf("IMAP IDLE 失败: %w", err)
	}
	select {
	case <-ctx.Done():
		_ = idle.Close()
		return ctx.Err()
	case <-changed:
		_ = idle.Close()
		if notify != nil {
			notify()
		}
		return nil
	}
}
