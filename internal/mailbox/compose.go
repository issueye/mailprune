package mailbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"strings"
	"time"

	gomail "github.com/emersion/go-message/mail"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/store"
)

// MaxAttachmentTotal caps one message's attachments. Most providers
// reject beyond ~25 MB; failing locally beats a DATA-stage refusal.
const MaxAttachmentTotal = 25 << 20

// DraftInput is the compose form: raw address strings as typed, plus
// attachment references already copied into the attachments directory.
type DraftInput struct {
	ID          int64 // 0 = new draft
	AccountID   int64
	To          string
	Cc          string
	Bcc         string
	Subject     string
	Body        string
	InReplyTo   string
	References  string
	Attachments []store.DraftAttachment
}

// ParseAddresses parses a comma/semicolon separated address list,
// accepting "Name <addr>" (quoted names may contain commas:
// "Doe, John" <a@b>) and bare addresses. Empty input is empty.
func ParseAddresses(s string) ([]mail.Address, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	parsed, err := stdmail.ParseAddressList(s)
	if err != nil {
		// Semicolons as separators (Outlook habit): retry with
		// them as commas, but only outside quoted display names
		// so a name containing ';' survives intact.
		parsed, err = stdmail.ParseAddressList(semicolonsToCommas(s))
		if err != nil {
			return nil, fmt.Errorf("地址格式不正确: %s", s)
		}
	}
	out := make([]mail.Address, 0, len(parsed))
	for _, addr := range parsed {
		if !strings.Contains(addr.Address, "@") {
			return nil, fmt.Errorf("地址格式不正确: %s", addr.Address)
		}
		out = append(out, mail.Address{Name: addr.Name, Addr: addr.Address})
	}
	return out, nil
}

// semicolonsToCommas rewrites ';' separators to ',' outside quoted
// strings (backslash escapes honored inside quotes).
func semicolonsToCommas(s string) string {
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inQuote && c == '\\' && i+1 < len(s):
			b.WriteByte(c)
			i++
			b.WriteByte(s[i])
		case c == '"':
			inQuote = !inQuote
			b.WriteByte(c)
		case c == ';' && !inQuote:
			b.WriteByte(',')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func formatAddresses(addrs []mail.Address) string {
	parts := make([]string, len(addrs))
	for i, addr := range addrs {
		parts[i] = addr.String()
	}
	return strings.Join(parts, ", ")
}

// outgoing validates the form and builds the neutral outgoing message,
// loading attachment bytes from the content-addressed directory.
func (s *Service) outgoing(account store.Account, input DraftInput) (mail.Outgoing, error) {
	to, err := ParseAddresses(input.To)
	if err != nil {
		return mail.Outgoing{}, err
	}
	cc, err := ParseAddresses(input.Cc)
	if err != nil {
		return mail.Outgoing{}, err
	}
	bcc, err := ParseAddresses(input.Bcc)
	if err != nil {
		return mail.Outgoing{}, err
	}
	out := mail.Outgoing{
		From: mail.Address{Name: account.Settings.DisplayName,
			Addr: account.Settings.Email},
		To: to, Cc: cc, Bcc: bcc,
		Subject:   strings.TrimSpace(input.Subject),
		Text:      input.Body,
		InReplyTo: strings.TrimSpace(input.InReplyTo),
	}
	if refs := strings.Fields(input.References); len(refs) > 0 {
		out.References = refs
	}
	var total int64
	for _, att := range input.Attachments {
		// Bound before reading: attachment bytes ride in memory
		// into the MIME build, so the cap is checked on the file
		// size first, never after loading an oversized file.
		if info, err := os.Stat(s.attachmentPath(att.StoragePath)); err == nil &&
			total+info.Size() > MaxAttachmentTotal {
			return mail.Outgoing{}, fmt.Errorf("附件总大小超过 %d MB 上限",
				MaxAttachmentTotal>>20)
		}
		data, err := os.ReadFile(s.attachmentPath(att.StoragePath))
		if err != nil {
			return mail.Outgoing{}, fmt.Errorf("附件 %s 读取失败: %w", att.Filename, err)
		}
		total += int64(len(data))
		if total > MaxAttachmentTotal {
			return mail.Outgoing{}, fmt.Errorf("附件总大小超过 %d MB 上限",
				MaxAttachmentTotal>>20)
		}
		mimeType := att.MimeType
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		out.Attachments = append(out.Attachments, mail.OutgoingAttachment{
			Filename: att.Filename, MimeType: mimeType, Data: data})
	}
	return out, nil
}

func newMessageID(from string) string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	domain := "mailprune.local"
	if _, host, ok := strings.Cut(from, "@"); ok && host != "" {
		domain = host
	}
	return "<" + hex.EncodeToString(raw[:]) + "@" + domain + ">"
}

// buildMIME renders the raw message. includeBcc=false is the SMTP copy
// (Bcc recipients ride in RCPT only); true is the Sent/Drafts copy.
// Chinese subjects and filenames are RFC 2047/2231 encoded by go-message.
func buildMIME(out mail.Outgoing, includeBcc bool) ([]byte, string, error) {
	if out.MessageID == "" {
		out.MessageID = newMessageID(out.From.Addr)
	}
	var header gomail.Header
	header.SetDate(time.Now())
	header.SetMessageID(strings.Trim(out.MessageID, "<>"))
	header.SetSubject(out.Subject)
	setAddrs := func(key string, addrs []mail.Address) {
		if len(addrs) == 0 {
			return
		}
		list := make([]*gomail.Address, len(addrs))
		for i, addr := range addrs {
			list[i] = &gomail.Address{Name: addr.Name, Address: addr.Addr}
		}
		header.SetAddressList(key, list)
	}
	setAddrs("From", []mail.Address{out.From})
	setAddrs("To", out.To)
	setAddrs("Cc", out.Cc)
	if includeBcc {
		setAddrs("Bcc", out.Bcc)
	}
	// go-message adds the angle brackets itself.
	stripIDs := func(ids []string) []string {
		out := make([]string, len(ids))
		for i, id := range ids {
			out[i] = strings.Trim(id, "<>")
		}
		return out
	}
	if out.InReplyTo != "" {
		header.SetMsgIDList("In-Reply-To", stripIDs([]string{out.InReplyTo}))
	}
	if len(out.References) > 0 {
		header.SetMsgIDList("References", stripIDs(out.References))
	}
	header.Set("X-Mailer", "MailPrune")

	var buf bytes.Buffer
	writer, err := gomail.CreateWriter(&buf, header)
	if err != nil {
		return nil, "", err
	}
	var inline gomail.InlineHeader
	inline.Set("Content-Type", "text/plain; charset=utf-8")
	part, err := writer.CreateSingleInline(inline)
	if err != nil {
		return nil, "", err
	}
	body := strings.ReplaceAll(strings.ReplaceAll(out.Text, "\r\n", "\n"), "\n", "\r\n")
	if !strings.HasSuffix(body, "\r\n") {
		body += "\r\n"
	}
	if _, err := part.Write([]byte(body)); err != nil {
		return nil, "", err
	}
	if err := part.Close(); err != nil {
		return nil, "", err
	}
	for _, att := range out.Attachments {
		var attHeader gomail.AttachmentHeader
		attHeader.Set("Content-Type", att.MimeType)
		attHeader.SetFilename(att.Filename)
		attPart, err := writer.CreateAttachment(attHeader)
		if err != nil {
			return nil, "", err
		}
		if _, err := attPart.Write(att.Data); err != nil {
			return nil, "", err
		}
		if err := attPart.Close(); err != nil {
			return nil, "", err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), out.MessageID, nil
}

// AddComposeAttachment copies a local file into the content-addressed
// attachments directory and returns its draft reference.
func (s *Service) AddComposeAttachment(path string) (store.DraftAttachment, error) {
	info, err := os.Stat(path)
	if err != nil {
		return store.DraftAttachment{}, fmt.Errorf("附件不存在: %s", path)
	}
	if info.IsDir() {
		return store.DraftAttachment{}, fmt.Errorf("附件是目录: %s", path)
	}
	if info.Size() > MaxAttachmentTotal {
		return store.DraftAttachment{}, fmt.Errorf("附件 %s 超过 %d MB 上限",
			filepath.Base(path), MaxAttachmentTotal>>20)
	}
	src, err := os.Open(path)
	if err != nil {
		return store.DraftAttachment{}, err
	}
	defer func() { _ = src.Close() }()
	relPath, digest, size, err := s.storeAttachmentStream(
		func(w io.Writer) (int64, error) {
			return io.Copy(w, io.LimitReader(src, MaxAttachmentTotal+1))
		})
	if err != nil {
		return store.DraftAttachment{}, err
	}
	if size > MaxAttachmentTotal {
		return store.DraftAttachment{}, fmt.Errorf("附件 %s 超过 %d MB 上限",
			filepath.Base(path), MaxAttachmentTotal>>20)
	}
	mimeType := mime.TypeByExtension(filepath.Ext(path))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return store.DraftAttachment{
		Filename:    SafeFilename(filepath.Base(path)),
		MimeType:    mimeType,
		Size:        size,
		SHA256:      digest,
		StoragePath: relPath,
	}, nil
}

func replySubject(subject, prefix string) string {
	trimmed := strings.TrimSpace(subject)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, strings.ToLower(prefix)) {
		return trimmed
	}
	if trimmed == "" {
		return prefix + "（无主题）"
	}
	return prefix + trimmed
}

func quoteBody(msg store.Message) string {
	var b strings.Builder
	when := time.UnixMilli(msg.Message.DateUnixMilli).Format("2006-01-02 15:04")
	from := msg.Message.FromName
	if from == "" {
		from = msg.Message.FromAddr
	}
	fmt.Fprintf(&b, "\n\n在 %s，%s <%s> 写道：\n", when, from, msg.Message.FromAddr)
	for _, line := range strings.Split(strings.TrimRight(msg.Message.BodyText, "\n"), "\n") {
		b.WriteString("> " + line + "\n")
	}
	return b.String()
}

// ReplyInput builds a reply (or reply-all) draft for a message. The
// sending account is the message's own account, so unified-view replies
// never go out under the wrong identity. The reply goes to Reply-To
// when the sender set one (mailing lists, no-reply senders with a
// monitored reply address), falling back to From.
func (s *Service) ReplyInput(msg store.Message, all bool) DraftInput {
	account, _ := s.store.GetAccount(msg.AccountID)
	self := strings.ToLower(account.Settings.Email)
	replyTo := mail.Address{Name: msg.Message.FromName, Addr: msg.Message.FromAddr}
	if msg.Message.ReplyToAddr != "" {
		replyTo = mail.Address{Name: msg.Message.ReplyToName, Addr: msg.Message.ReplyToAddr}
	}
	input := DraftInput{
		AccountID:  msg.AccountID,
		To:         replyTo.String(),
		Subject:    replySubject(msg.Message.Subject, "Re: "),
		Body:       quoteBody(msg),
		InReplyTo:  msg.Message.MessageID,
		References: strings.TrimSpace(msg.Message.References + " " + msg.Message.MessageID),
	}
	if all {
		seen := map[string]bool{self: true,
			strings.ToLower(replyTo.Addr):         true,
			strings.ToLower(msg.Message.FromAddr): true}
		var cc []string
		for _, list := range []string{msg.Message.ToAddrs, msg.Message.CcAddrs} {
			for _, addr := range strings.Split(list, ",") {
				addr = strings.TrimSpace(addr)
				if addr == "" || seen[strings.ToLower(addr)] {
					continue
				}
				seen[strings.ToLower(addr)] = true
				cc = append(cc, addr)
			}
		}
		input.Cc = strings.Join(cc, ", ")
	}
	return input
}

// ForwardInput builds a forward draft, carrying the original
// attachments (downloaded first when needed). Attachment failures are
// reported in the returned note, not fatal.
func (s *Service) ForwardInput(ctx context.Context, msg store.Message) (DraftInput, string) {
	var b strings.Builder
	b.WriteString("\n\n---------- 转发的邮件 ----------\n")
	fmt.Fprintf(&b, "发件人: %s <%s>\n", msg.Message.FromName, msg.Message.FromAddr)
	fmt.Fprintf(&b, "日期: %s\n", time.UnixMilli(msg.Message.DateUnixMilli).Format("2006-01-02 15:04"))
	fmt.Fprintf(&b, "主题: %s\n", msg.Message.Subject)
	fmt.Fprintf(&b, "收件人: %s\n\n", msg.Message.ToAddrs)
	b.WriteString(msg.Message.BodyText)
	input := DraftInput{
		AccountID: msg.AccountID,
		Subject:   replySubject(msg.Message.Subject, "Fwd: "),
		Body:      b.String(),
	}
	var notes []string
	for _, att := range msg.Attachments {
		downloaded, err := s.DownloadAttachment(ctx, att.ID)
		if err != nil {
			notes = append(notes, "附件 "+att.Meta.Filename+" 未能带上："+err.Error())
			continue
		}
		input.Attachments = append(input.Attachments, store.DraftAttachment{
			Filename:    att.Meta.Filename,
			MimeType:    att.Meta.MimeType,
			Size:        downloaded.Meta.Size,
			SHA256:      downloaded.SHA256,
			StoragePath: downloaded.StoragePath,
		})
	}
	return input, strings.Join(notes, "；")
}
