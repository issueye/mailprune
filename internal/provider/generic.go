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
	// Timeout bounds one whole operation (dial, handshake, login, list)
	// as a single budget; a caller context deadline wins if sooner.
	Timeout time.Duration
	// TLSConfig, when set, is the base TLS configuration (tests point
	// RootCAs at a local CA). ServerName and MinVersion are filled in
	// when empty; certificate verification is never disabled here.
	TLSConfig *tls.Config
}

// NewGeneric returns the generic adapter with a sane timeout.
func NewGeneric() *Generic { return &Generic{Timeout: 30 * time.Second} }

func (g *Generic) timeout() time.Duration {
	if g.Timeout <= 0 {
		return 30 * time.Second
	}
	return g.Timeout
}

func (g *Generic) tlsConfig(host string) *tls.Config {
	var cfg *tls.Config
	if g.TLSConfig != nil {
		cfg = g.TLSConfig.Clone()
	} else {
		cfg = &tls.Config{}
	}
	if cfg.ServerName == "" {
		cfg.ServerName = host
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	return cfg
}

// session is one bounded connection: ctx carries the deadline, the conn
// deadline enforces it on reads/writes, and cancellation closes the conn
// so a blocked protocol read returns instead of hanging past the budget.
type session struct {
	ctx    context.Context
	cancel context.CancelFunc
	conn   net.Conn
	stop   chan struct{}
}

func (g *Generic) dial(ctx context.Context, host string, port int, security mail.Security) (*session, error) {
	return g.dialBounded(ctx, host, port, security, true)
}

// dialBounded with bounded=false leaves the session open-ended (IDLE
// watch): only the caller's context ends it.
func (g *Generic) dialBounded(ctx context.Context, host string, port int, security mail.Security, bounded bool) (*session, error) {
	var cancel context.CancelFunc
	if bounded {
		ctx, cancel = context.WithTimeout(ctx, g.timeout())
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := &net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		cancel()
		return nil, err
	}
	s := &session{ctx: ctx, cancel: cancel, conn: conn, stop: make(chan struct{})}
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-s.stop:
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if security != mail.SecurityStartTLS {
		tlsConn := tls.Client(conn, g.tlsConfig(host))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			s.close()
			return nil, err
		}
		s.conn = tlsConn
		if deadline, ok := ctx.Deadline(); ok {
			_ = tlsConn.SetDeadline(deadline)
		}
	}
	return s, nil
}

func (s *session) close() {
	close(s.stop)
	s.cancel()
	_ = s.conn.Close()
}

// remaining is the time left in the session budget.
func (s *session) remaining() time.Duration {
	deadline, ok := s.ctx.Deadline()
	if !ok {
		return time.Minute
	}
	if d := time.Until(deadline); d > 0 {
		return d
	}
	return time.Millisecond
}

// dialIMAP opens and logs in an IMAP session. The caller closes the
// returned session (which closes the connection).
func (g *Generic) dialIMAP(ctx context.Context, settings mail.Settings, secret string, unilateral *imapclient.UnilateralDataHandler) (*imapclient.Client, *session, error) {
	return g.dialIMAPBounded(ctx, settings, secret, unilateral, true)
}

func (g *Generic) dialIMAPBounded(ctx context.Context, settings mail.Settings, secret string, unilateral *imapclient.UnilateralDataHandler, bounded bool) (*imapclient.Client, *session, error) {
	s, err := g.dialBounded(ctx, settings.IMAPHost, settings.IMAPPort, settings.IMAPSecurity, bounded)
	if err != nil {
		return nil, nil, fmt.Errorf("IMAP 连接失败: %w", err)
	}
	opts := &imapclient.Options{
		TLSConfig:             g.tlsConfig(settings.IMAPHost),
		UnilateralDataHandler: unilateral,
	}
	var client *imapclient.Client
	if settings.IMAPSecurity == mail.SecurityStartTLS {
		client, err = imapclient.NewStartTLS(s.conn, opts)
		if err != nil {
			s.close()
			return nil, nil, fmt.Errorf("IMAP STARTTLS 失败: %w", err)
		}
		// The conn was upgraded in place; keep deadline enforcement.
		if deadline, ok := s.ctx.Deadline(); ok {
			_ = s.conn.SetDeadline(deadline)
		}
	} else {
		client = imapclient.New(s.conn, opts)
	}
	if err := client.Login(settings.Email, secret).Wait(); err != nil {
		_ = client.Close()
		s.close()
		return nil, nil, fmt.Errorf("IMAP 登录失败: %w", err)
	}
	// No ID handshake: go-imap v2 beta breaks the session parsing a
	// list-form "* ID (...)" response (reproduced against the fake
	// server in tests), and real servers answer in list form. Revisit
	// when the library fixes it; servers that demand ID will surface
	// their login error verbatim.
	return client, s, nil
}

// TestIMAP implements Tester: TLS login, then LIST with special-use mapping.
func (g *Generic) TestIMAP(ctx context.Context, settings mail.Settings, secret string) ([]mail.Folder, error) {
	client, s, err := g.dialIMAP(ctx, settings, secret, nil)
	if err != nil {
		return nil, err
	}
	defer s.close()
	defer func() { _ = client.Close() }()
	defer func() { _ = client.Logout().Wait() }()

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

// chooseAuthMechanism picks a SASL mechanism from the server's AUTH
// advertisement: PLAIN when offered, LOGIN otherwise (some large
// providers advertise only LOGIN). Empty means neither is usable.
func chooseAuthMechanism(advertised string) string {
	mechs := strings.Fields(strings.ToUpper(advertised))
	for _, want := range []string{"PLAIN", "LOGIN"} {
		for _, mech := range mechs {
			if mech == want {
				return want
			}
		}
	}
	return ""
}

// TestSMTP implements Tester: TLS connect + AUTH, no message sent.
func (g *Generic) TestSMTP(ctx context.Context, settings mail.Settings, secret string) error {
	s, err := g.dial(ctx, settings.SMTPHost, settings.SMTPPort, settings.SMTPSecurity)
	if err != nil {
		return fmt.Errorf("SMTP 连接失败: %w", err)
	}
	defer s.close()
	var client *smtp.Client
	if settings.SMTPSecurity == mail.SecurityStartTLS {
		client, err = smtp.NewClientStartTLS(s.conn, g.tlsConfig(settings.SMTPHost))
		if err != nil {
			return fmt.Errorf("SMTP STARTTLS 失败: %w", err)
		}
		if deadline, ok := s.ctx.Deadline(); ok {
			_ = s.conn.SetDeadline(deadline)
		}
	} else {
		client = smtp.NewClient(s.conn)
	}
	defer func() { _ = client.Close() }()
	client.CommandTimeout = s.remaining()
	if err := client.Hello("mailprune.local"); err != nil {
		return fmt.Errorf("SMTP 问候失败: %w", err)
	}
	client.CommandTimeout = s.remaining()
	_, advertised := client.Extension("AUTH")
	var auth sasl.Client
	switch chooseAuthMechanism(advertised) {
	case "PLAIN":
		auth = sasl.NewPlainClient("", settings.Email, secret)
	case "LOGIN":
		auth = sasl.NewLoginClient(settings.Email, secret)
	default:
		if advertised == "" {
			return fmt.Errorf("SMTP 服务器未宣告 AUTH，无法登录")
		}
		return fmt.Errorf("SMTP 服务器只支持不支持的认证方式: %s", advertised)
	}
	if err := client.Auth(auth); err != nil {
		return fmt.Errorf("SMTP 登录失败: %w", err)
	}
	client.CommandTimeout = s.remaining()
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
