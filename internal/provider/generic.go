package provider

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/learningdog1/mailprune/internal/mail"
)

// Generic is the standard IMAP/SMTP adapter every preset shares.
type Generic struct {
	// Timeout bounds dial + login + list as one budget.
	Timeout time.Duration
}

// NewGeneric returns the generic adapter with a sane timeout.
func NewGeneric() *Generic { return &Generic{Timeout: 30 * time.Second} }

func (g *Generic) dialer() *net.Dialer {
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &net.Dialer{Timeout: timeout}
}

// TestIMAP implements Tester: TLS login, then LIST with special-use mapping.
func (g *Generic) TestIMAP(ctx context.Context, settings mail.Settings, secret string) ([]mail.Folder, error) {
	addr := net.JoinHostPort(settings.IMAPHost, strconv.Itoa(settings.IMAPPort))
	opts := &imapclient.Options{
		TLSConfig: &tls.Config{ServerName: settings.IMAPHost, MinVersion: tls.VersionTLS12},
		Dialer:    g.dialer(),
	}
	var (
		client *imapclient.Client
		err    error
	)
	switch settings.IMAPSecurity {
	case mail.SecurityStartTLS:
		client, err = imapclient.DialStartTLS(addr, opts)
	default:
		client, err = imapclient.DialTLS(addr, opts)
	}
	if err != nil {
		return nil, fmt.Errorf("IMAP 连接失败: %w", err)
	}
	defer func() { _ = client.Close() }()

	if err := client.Login(settings.Email, secret).Wait(); err != nil {
		return nil, fmt.Errorf("IMAP 登录失败: %w", err)
	}
	defer func() { _ = client.Logout().Wait() }()

	// Some servers need an ID handshake before they serve LIST properly;
	// failure here is not fatal to the test.
	_, _ = client.ID(&imap.IDData{Name: "MailPrune"}).Wait()

	listed, err := client.List("", "*", nil).Collect()
	if err != nil {
		return nil, fmt.Errorf("IMAP 文件夹列表失败: %w", err)
	}
	folders := make([]mail.Folder, 0, len(listed))
	for _, data := range listed {
		folders = append(folders, mail.Folder{
			Name:       data.Mailbox,
			Delimiter:  data.Delim,
			Special:    specialUse(data),
			Selectable: !hasAttr(data, imap.MailboxAttrNoSelect),
		})
	}
	return folders, nil
}

// TestSMTP implements Tester: TLS connect + AUTH, no message sent.
func (g *Generic) TestSMTP(ctx context.Context, settings mail.Settings, secret string) error {
	addr := net.JoinHostPort(settings.SMTPHost, strconv.Itoa(settings.SMTPPort))
	tlsConfig := &tls.Config{ServerName: settings.SMTPHost, MinVersion: tls.VersionTLS12}
	var (
		client *smtp.Client
		err    error
	)
	switch settings.SMTPSecurity {
	case mail.SecurityStartTLS:
		client, err = smtp.DialStartTLS(addr, tlsConfig)
	default:
		client, err = smtp.DialTLS(addr, tlsConfig)
	}
	if err != nil {
		return fmt.Errorf("SMTP 连接失败: %w", err)
	}
	defer func() { _ = client.Close() }()
	if err := client.Hello("mailprune.local"); err != nil {
		return fmt.Errorf("SMTP 问候失败: %w", err)
	}
	auth := sasl.NewPlainClient("", settings.Email, secret)
	if err := client.Auth(auth); err != nil {
		return fmt.Errorf("SMTP 登录失败: %w", err)
	}
	return client.Quit()
}

func hasAttr(data *imap.ListData, attr imap.MailboxAttr) bool {
	for _, a := range data.Attrs {
		if a == attr {
			return true
		}
	}
	return false
}

// specialUse maps a listed folder to its neutral role: SPECIAL-USE
// attributes first, well-known names as the fallback for servers that
// do not advertise them.
func specialUse(data *imap.ListData) mail.SpecialUse {
	for _, attr := range data.Attrs {
		switch attr {
		case imap.MailboxAttrSent:
			return mail.SpecialSent
		case imap.MailboxAttrDrafts:
			return mail.SpecialDrafts
		case imap.MailboxAttrTrash:
			return mail.SpecialTrash
		case imap.MailboxAttrJunk:
			return mail.SpecialJunk
		case imap.MailboxAttrArchive, imap.MailboxAttrAll:
			return mail.SpecialArchive
		}
	}
	name := strings.ToLower(data.Mailbox)
	if data.Delim != 0 {
		if idx := strings.LastIndex(name, string(data.Delim)); idx >= 0 {
			name = name[idx+len(string(data.Delim)):]
		}
	}
	switch name {
	case "inbox":
		return mail.SpecialInbox
	case "sent", "sent messages", "sent items", "已发送", "已发送邮件":
		return mail.SpecialSent
	case "drafts", "draft", "草稿", "草稿箱":
		return mail.SpecialDrafts
	case "trash", "deleted", "deleted messages", "deleted items", "垃圾箱", "已删除", "已删除邮件":
		return mail.SpecialTrash
	case "junk", "spam", "junk e-mail", "垃圾邮件":
		return mail.SpecialJunk
	case "archive", "archives", "all mail", "归档", "所有邮件":
		return mail.SpecialArchive
	}
	return mail.SpecialNone
}
