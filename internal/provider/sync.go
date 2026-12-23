package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"

	"github.com/learningdog1/mailprune/internal/mail"
)

// Syncer is the read-sync side of an adapter: incremental folder sync
// plus an IDLE watch. The mailbox engine owns scheduling and storage;
// the adapter owns the wire. Sync fetches envelope + BODYSTRUCTURE
// only; bodies and attachment bytes come through Fetcher, on demand.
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

// Fetcher is the on-demand side: one message's body, or one attachment
// part's decoded bytes. Separate from Syncer so envelope sync stays
// cheap and bodies arrive progressively.
type Fetcher interface {
	FetchBody(ctx context.Context, settings mail.Settings, secret string,
		folder string, uid uint32) (mail.BodyContent, []mail.Attachment, error)
	FetchAttachment(ctx context.Context, settings mail.Settings, secret string,
		folder string, uid uint32, partID, encoding string) ([]byte, error)
}

// Sync implements Syncer: LIST, then per selectable folder EXAMINE,
// present-UID/flag reconciliation, and envelope+structure fetch for
// new UIDs only.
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
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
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
		joinAddrs := func(addrs []imap.Address) string {
			var out []string
			for _, addr := range addrs {
				if a := addr.Addr(); a != "" {
					out = append(out, a)
				}
			}
			return strings.Join(out, ", ")
		}
		m.ToAddrs = joinAddrs(env.To)
		m.CcAddrs = joinAddrs(env.Cc)
	}
	if m.DateUnixMilli == 0 && !buf.InternalDate.IsZero() {
		m.DateUnixMilli = buf.InternalDate.UnixMilli()
	}
	if buf.BodyStructure != nil {
		m.Attachments = attachmentsFromStructure(buf.BodyStructure)
		m.HasAttachments = len(m.Attachments) > 0
	}
	return m
}

// isAttachmentPart is the single classification both attachment
// sources share — BODYSTRUCTURE at sync time and the MIME tree at
// body-fetch time — so the two never disagree and produce duplicate
// cards. Inline images count even without a filename (a Content-ID
// or a bare image part in multipart/related is still downloadable);
// text/plain and text/html bodies never do unless explicitly attached.
func isAttachmentPart(mediaType, disposition, filename, contentID string) bool {
	mediaType = strings.ToLower(mediaType)
	disposition = strings.ToLower(disposition)
	if disposition == "attachment" {
		return true
	}
	if mediaType == "text/plain" || mediaType == "text/html" {
		return false
	}
	if disposition == "inline" || filename != "" || contentID != "" {
		return true
	}
	// Any other non-text leaf (unnamed PDF, signature, embedded
	// message…) is an attachment, never body text.
	return !strings.HasPrefix(mediaType, "text/")
}

// decodeFilename turns an RFC 2047 encoded-word filename (as some
// servers report it in BODYSTRUCTURE params) into UTF-8, matching the
// name the MIME parser produces for the same part.
func decodeFilename(name string) string {
	if name == "" {
		return ""
	}
	dec := &mime.WordDecoder{CharsetReader: charsetReader}
	if out, err := dec.DecodeHeader(name); err == nil {
		return out
	}
	return name
}

// attachmentsFromStructure walks BODYSTRUCTURE and records every
// attachment part with its IMAP part path (e.g. "1.2") for later
// on-demand fetch. Inline images keep their Content-ID.
func attachmentsFromStructure(bs imap.BodyStructure) []mail.Attachment {
	var out []mail.Attachment
	bs.Walk(func(path []int, part imap.BodyStructure) bool {
		single, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		media := single.MediaType()
		disp := single.Disposition()
		disposition := ""
		if disp != nil {
			disposition = strings.ToLower(disp.Value)
		}
		filename := decodeFilename(single.Filename())
		contentID := strings.Trim(single.ID, "<>")
		if !isAttachmentPart(media, disposition, filename, contentID) {
			return true
		}
		partID := "1"
		if len(path) > 0 {
			nums := make([]string, len(path))
			for i, n := range path {
				nums[i] = strconv.Itoa(n)
			}
			partID = strings.Join(nums, ".")
		}
		if filename == "" {
			filename = defaultPartFilename(media)
		}
		out = append(out, mail.Attachment{
			PartID:    partID,
			Filename:  filename,
			MimeType:  media,
			Size:      int64(single.Size),
			ContentID: contentID,
			Encoding:  strings.ToLower(single.Encoding),
			Inline:    disposition == "inline" || strings.HasPrefix(media, "image/"),
		})
		return true
	})
	return out
}

// defaultPartFilename names an unnamed part (typically an inline
// image) so it can be shown and saved.
func defaultPartFilename(mediaType string) string {
	_, subtype, _ := strings.Cut(mediaType, "/")
	subtype = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(subtype))
	if subtype == "" {
		subtype = "bin"
	}
	if strings.HasPrefix(mediaType, "image/") {
		return "inline." + subtype
	}
	return "attachment." + subtype
}

// fetchOne dials, selects the folder read-only and fetches one UID.
func (g *Generic) fetchOne(ctx context.Context, settings mail.Settings, secret string,
	folder string, uid uint32, opts *imap.FetchOptions) (*imapclient.FetchMessageBuffer, error) {
	client, s, err := g.dialIMAP(ctx, settings, secret, nil)
	if err != nil {
		return nil, err
	}
	defer s.close()
	defer func() { _ = client.Close() }()
	defer func() { _ = client.Logout().Wait() }()
	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return nil, fmt.Errorf("IMAP 打开文件夹 %s 失败: %w", folder, err)
	}
	uidSet := imap.UIDSet{}
	uidSet.AddNum(imap.UID(uid))
	buffers, err := client.Fetch(uidSet, opts).Collect()
	if err != nil {
		return nil, fmt.Errorf("IMAP 拉取邮件失败: %w", err)
	}
	if len(buffers) == 0 {
		return nil, fmt.Errorf("邮件在服务器上不存在（可能已被删除）")
	}
	return buffers[0], nil
}

// FetchBody implements Fetcher: BODY.PEEK[] parsed to text, links and
// attachment metadata. Peek keeps the seen flag untouched.
func (g *Generic) FetchBody(ctx context.Context, settings mail.Settings, secret string,
	folder string, uid uint32) (mail.BodyContent, []mail.Attachment, error) {
	buf, err := g.fetchOne(ctx, settings, secret, folder, uid, &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{{Peek: true}},
	})
	if err != nil {
		return mail.BodyContent{}, nil, err
	}
	var raw []byte
	for _, section := range buf.BodySection {
		raw = append(raw, section.Bytes...)
	}
	m := mail.Message{}
	parseBody(&m, raw)
	if m.Attachments == nil {
		// Non-nil empty: the fetched set is authoritative, so the
		// store reconciles stale attachment rows away.
		m.Attachments = []mail.Attachment{}
	}
	return mail.BodyContent{Text: m.BodyText, RemoteImages: m.RemoteImages,
			Links: m.Links, References: m.References, CcAddrs: m.CcAddrs},
		m.Attachments, nil
}

// FetchAttachment implements Fetcher: BODY.PEEK[part] decoded per the
// part's transfer encoding.
func (g *Generic) FetchAttachment(ctx context.Context, settings mail.Settings, secret string,
	folder string, uid uint32, partID, encoding string) ([]byte, error) {
	var part []int
	for _, seg := range strings.Split(partID, ".") {
		n, err := strconv.Atoi(seg)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("附件 part 无效: %q", partID)
		}
		part = append(part, n)
	}
	buf, err := g.fetchOne(ctx, settings, secret, folder, uid, &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{{Peek: true, Part: part}},
	})
	if err != nil {
		return nil, err
	}
	var raw []byte
	for _, section := range buf.BodySection {
		raw = append(raw, section.Bytes...)
	}
	return decodePart(raw, encoding)
}

func decodePart(raw []byte, encoding string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		cleaned := strings.Join(strings.Fields(string(raw)), "")
		decoded, err := base64.StdEncoding.DecodeString(cleaned)
		if err != nil {
			return nil, fmt.Errorf("附件 base64 解码失败: %w", err)
		}
		return decoded, nil
	case "quoted-printable":
		decoded, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(raw)))
		if err != nil {
			return nil, fmt.Errorf("附件 quoted-printable 解码失败: %w", err)
		}
		return decoded, nil
	default: // 7bit / 8bit / binary / unknown: as-is
		return raw, nil
	}
}

// parseBody extracts plain text (HTML converted, remote images flagged,
// never loaded) and attachment metadata from a raw message. The MIME
// tree is walked with IMAP part numbering — a multipart's children are
// 1, 2, … and a nested multipart at path p numbers its children
// p.1, p.2, … — so PartIDs match BODYSTRUCTURE exactly and attachment
// downloads fetch the part the card names. (Counting flattened leaves
// instead misnumbered every part after a nested multipart.)
func parseBody(m *mail.Message, raw []byte) {
	reader, err := gomail.CreateReader(bytes.NewReader(raw))
	if err == nil {
		m.References = strings.Join(strings.Fields(reader.Header.Get("References")), " ")
		if cc, err := reader.Header.AddressList("Cc"); err == nil {
			var addrs []string
			for _, addr := range cc {
				addrs = append(addrs, addr.Address)
			}
			m.CcAddrs = strings.Join(addrs, ", ")
		}
	}
	entity, err := message.Read(bytes.NewReader(raw))
	if err != nil && entity == nil {
		// Malformed MIME: keep whatever follows the header block.
		if _, body, ok := strings.Cut(string(raw), "\r\n\r\n"); ok {
			m.BodyText = strings.TrimSpace(body)
		}
		return
	}
	var textParts, htmlParts []string
	var walk func(e *message.Entity, path string)
	walk = func(e *message.Entity, path string) {
		if mr := e.MultipartReader(); mr != nil {
			for i := 1; ; i++ {
				part, err := mr.NextPart()
				if err != nil {
					break
				}
				childPath := strconv.Itoa(i)
				if path != "" {
					childPath = path + "." + childPath
				}
				walk(part, childPath)
			}
			return
		}
		// Leaf. The top-level single part is BODY[1] / BODY[TEXT].
		partID := path
		if partID == "" {
			partID = "1"
		}
		contentType, typeParams, _ := e.Header.ContentType()
		if contentType == "" {
			contentType = "text/plain"
		}
		disposition, dispParams, _ := e.Header.ContentDisposition()
		filename := decodeFilename(dispParams["filename"])
		if filename == "" {
			filename = decodeFilename(typeParams["name"])
		}
		contentID := strings.Trim(e.Header.Get("Content-Id"), "<>")
		body, _ := io.ReadAll(io.LimitReader(e.Body, 32<<20))
		switch {
		case isAttachmentPart(contentType, disposition, filename, contentID):
			if filename == "" {
				filename = defaultPartFilename(contentType)
			}
			m.Attachments = append(m.Attachments, mail.Attachment{
				PartID:    partID,
				Filename:  filename,
				MimeType:  contentType,
				Size:      int64(len(body)),
				ContentID: contentID,
				Encoding:  strings.ToLower(e.Header.Get("Content-Transfer-Encoding")),
				Inline:    disposition == "inline" || strings.HasPrefix(contentType, "image/"),
			})
		case strings.HasPrefix(contentType, "text/html"):
			htmlParts = append(htmlParts, string(body))
		default: // text/plain and any other inline text
			textParts = append(textParts, string(body))
		}
	}
	walk(entity, "")
	m.HasAttachments = len(m.Attachments) > 0
	if len(textParts) > 0 {
		m.BodyText = strings.TrimSpace(strings.Join(textParts, "\n"))
	} else if len(htmlParts) > 0 {
		joined := strings.Join(htmlParts, "\n")
		m.RemoteImages = remoteImageRe.MatchString(joined)
		m.BodyText = htmlToText(joined)
		m.Links = extractLinks(joined)
	}
	if len(m.Links) == 0 && m.BodyText != "" {
		m.Links = extractTextLinks(m.BodyText)
	}
}

var (
	anchorRe  = regexp.MustCompile(`(?is)<a\s[^>]*href\s*=\s*["'](https?://[^"']+)["'][^>]*>(.*?)</a>`)
	textURLRe = regexp.MustCompile(`https?://[^\s<>"')\]]+`)
)

// extractLinks pulls anchors out of HTML with their real target domain,
// so the UI can show where a link actually goes.
func extractLinks(htmlBody string) []mail.Link {
	var out []mail.Link
	seen := map[string]bool{}
	for _, match := range anchorRe.FindAllStringSubmatch(htmlBody, -1) {
		href := html.UnescapeString(match[1])
		if seen[href] {
			continue
		}
		seen[href] = true
		text := strings.TrimSpace(htmlToText(match[2]))
		out = append(out, mail.Link{Text: text, URL: href, Domain: linkDomain(href)})
		if len(out) >= 50 {
			break
		}
	}
	return out
}

func extractTextLinks(body string) []mail.Link {
	var out []mail.Link
	seen := map[string]bool{}
	for _, href := range textURLRe.FindAllString(body, -1) {
		href = strings.TrimRight(href, ".,;:!?")
		if seen[href] {
			continue
		}
		seen[href] = true
		out = append(out, mail.Link{URL: href, Domain: linkDomain(href)})
		if len(out) >= 50 {
			break
		}
	}
	return out
}

func linkDomain(href string) string {
	parsed, err := url.Parse(href)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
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
