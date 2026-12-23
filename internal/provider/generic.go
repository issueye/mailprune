package provider

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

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

// ErrAuthFailed marks an IMAP/SMTP authentication rejection, so the
// mailbox layer can tell a revoked OAuth access token (clear cache,
// refresh, maybe re-authorize) from a network failure.
var ErrAuthFailed = errors.New("provider: authentication failed")

// ErrConnection marks a connectivity failure — offline, DNS,
// refused, TLS handshake, timeout, dropped connection — as opposed
// to a server refusal. Queue layers use it to back off without
// counting the failure against retry caps: being offline for hours
// must not park queued work as conflicts/failures.
var ErrConnection = errors.New("provider: connection failed")

// IsConnectionError reports whether err is a connectivity failure.
func IsConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrConnection) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	text := err.Error()
	for _, marker := range []string{
		"连接失败", "connection refused", "connection reset",
		"broken pipe", "i/o timeout", "no such host",
		"network is unreachable", "EOF", "tls:", "handshake",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// IsAuthError reports whether err is an authentication rejection.
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrAuthFailed) {
		return true
	}
	text := err.Error()
	return strings.Contains(text, "登录失败") ||
		strings.Contains(text, "AUTHENTICATIONFAILED") ||
		strings.Contains(text, "535")
}

// annotateSelectError adds the ID-handshake hint to the cryptic
// refusal some servers give when no ID command preceded SELECT.
func annotateSelectError(folder string, err error) error {
	if err != nil && strings.Contains(err.Error(), "Unsafe Login") {
		return fmt.Errorf("IMAP 打开文件夹 %s 失败: %w（该服务器要求客户端先发送 ID 握手；QQ/163/126 预设会自动发送，手动配置请确认服务器地址）", folder, err)
	}
	return fmt.Errorf("IMAP 打开文件夹 %s 失败: %w", folder, err)
}

// loginError classifies an IMAP authentication failure. A tagged
// NO/BAD from the server is a real rejection: keep its original
// text and add an actionable hint. Anything else (EOF, reset,
// timeout — the server dropped the session without answering) is
// a connection failure, not proof the credential is wrong, and
// must not be reported as an auth rejection.
func loginError(settings mail.Settings, err error) error {
	var imapErr *imap.Error
	if errors.As(err, &imapErr) {
		hint := "请确认邮箱地址与密码/授权码无误"
		switch settings.ProviderKind {
		case "qq", "163", "126":
			hint = "请确认填的是授权码而非登录密码、已在邮箱网页端开启 IMAP 服务；授权码可能已过期，请重新生成后再试"
		}
		if settings.AuthKind == mail.AuthOAuth2 {
			hint = "OAuth 授权可能已失效，请重新授权"
		}
		return fmt.Errorf("IMAP 登录失败（%w）: %v（%s）", ErrAuthFailed, err, hint)
	}
	return fmt.Errorf("IMAP 登录连接中断（%w）: %v（服务器未返回拒绝原因；请检查网络后重试，若持续出现请确认已开启 IMAP 服务且授权码未过期）", ErrConnection, err)
}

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
	// Certificate verification is never optional, whatever base
	// config was injected.
	cfg.InsecureSkipVerify = false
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

func (g *Generic) dial(ctx context.Context, settings mail.Settings, host string, port int, security mail.Security) (*session, error) {
	return g.dialBounded(ctx, settings, host, port, security, true)
}

// dialBounded with bounded=false leaves the session open-ended (IDLE
// watch): only the caller's context ends it. When settings carries
// an effective proxy the connection tunnels through it — failure is
// final, never a silent direct retry (see proxy.go).
func (g *Generic) dialBounded(ctx context.Context, settings mail.Settings, host string, port int, security mail.Security, bounded bool) (*session, error) {
	var cancel context.CancelFunc
	if bounded {
		ctx, cancel = context.WithTimeout(ctx, g.timeout())
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	var conn net.Conn
	var err error
	if settings.Proxy.Enabled() {
		conn, err = dialThroughProxy(ctx, settings.Proxy, host, port)
	} else {
		addr := net.JoinHostPort(host, strconv.Itoa(port))
		dialer := &net.Dialer{}
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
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
	s, err := g.dialBounded(ctx, settings, settings.IMAPHost, settings.IMAPPort, settings.IMAPSecurity, bounded)
	if err != nil {
		return nil, nil, fmt.Errorf("IMAP 连接失败（%w）: %v", ErrConnection, err)
	}
	// Servers that demand an ID handshake get the response-filtering
	// conn (see id.go); implicit TLS only, because a STARTTLS upgrade
	// would push TLS bytes through the line filter.
	var idFilter *idFilterConn
	if needsIDHandshake(settings) && settings.IMAPSecurity != mail.SecurityStartTLS {
		idFilter = &idFilterConn{Conn: s.conn}
		s.conn = idFilter
	}
	opts := &imapclient.Options{
		TLSConfig:             g.tlsConfig(settings.IMAPHost),
		UnilateralDataHandler: unilateral,
		// Envelope subjects/names in legacy charsets (GBK etc.)
		// decode to UTF-8 instead of staying encoded-words.
		WordDecoder: &mime.WordDecoder{CharsetReader: charsetReader},
	}
	var client *imapclient.Client
	if settings.IMAPSecurity == mail.SecurityStartTLS {
		client, err = imapclient.NewStartTLS(s.conn, opts)
		if err != nil {
			s.close()
			return nil, nil, fmt.Errorf("IMAP STARTTLS 失败（%w）: %v", ErrConnection, err)
		}
		// The conn was upgraded in place; keep deadline enforcement.
		if deadline, ok := s.ctx.Deadline(); ok {
			_ = s.conn.SetDeadline(deadline)
		}
	} else {
		client = imapclient.New(s.conn, opts)
	}
	// IMAP is server-speaks-first: New only starts the read loop.
	// Some servers (QQ) silently discard commands that arrive
	// before their greeting — a LOGIN sent immediately vanishes
	// and the session later dies with EOF/timeout, looking like
	// an auth failure. Wait for the greeting before authenticating.
	if err := client.WaitGreeting(); err != nil {
		_ = client.Close()
		s.close()
		return nil, nil, fmt.Errorf("IMAP 连接失败（%w）: 服务器问候未完成: %v", ErrConnection, err)
	}
	if settings.AuthKind == mail.AuthOAuth2 {
		// secret carries the access token on the OAuth path.
		err = client.Authenticate(&xoauth2Client{email: settings.Email, token: secret})
	} else {
		err = client.Login(settings.Email, secret).Wait()
	}
	if err != nil {
		_ = client.Close()
		s.close()
		return nil, nil, loginError(settings, err)
	}
	if needsIDHandshake(settings) {
		if settings.IMAPSecurity == mail.SecurityStartTLS {
			_ = client.Close()
			s.close()
			return nil, nil, fmt.Errorf("该服务器（QQ/163/126 等）要求 ID 握手，当前实现需配合隐式 TLS（993 端口）；请改用 TLS 安全模式")
		}
		if _, err := client.ID(&imap.IDData{Name: "MailPrune", Version: "1.0"}).Wait(); err != nil {
			_ = client.Close()
			s.close()
			return nil, nil, fmt.Errorf("IMAP ID 握手失败（该服务器要求先发送客户端 ID 才能打开文件夹）: %w", err)
		}
		if idFilter != nil {
			idFilter.finish()
		}
	}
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

	listed, err := listFolders(client)
	if err != nil {
		return nil, err
	}
	folders := make([]mail.Folder, 0, len(listed))
	for _, data := range listed {
		folders = append(folders, classifyFolder(data, settings.ProviderKind))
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
	client, s, err := g.dialSMTP(ctx, settings, secret)
	if err != nil {
		return err
	}
	defer s.close()
	defer func() { _ = client.Close() }()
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

// listFolders lists every folder, requesting SPECIAL-USE attributes
// when the server advertises them: many servers only return role
// attributes on request, and guessing roles from (localized) names
// misclassifies them. A server that rejects the RETURN option
// despite advertising it falls back to a plain LIST.
func listFolders(client *imapclient.Client) ([]*imap.ListData, error) {
	if client.Caps().Has(imap.CapSpecialUse) {
		listed, err := client.List("", "*", &imap.ListOptions{ReturnSpecialUse: true}).Collect()
		if err == nil {
			return listed, nil
		}
	}
	listed, err := client.List("", "*", nil).Collect()
	if err != nil {
		return nil, fmt.Errorf("IMAP 文件夹列表失败: %w", err)
	}
	return listed, nil
}

// classifyFolder maps one LIST entry to the neutral folder model.
func classifyFolder(data *imap.ListData, providerKind string) mail.Folder {
	special, excluded := specialUse(data, providerKind)
	return mail.Folder{
		Name:       data.Mailbox,
		Delimiter:  data.Delim,
		Special:    special,
		Selectable: !hasAttr(data, imap.MailboxAttrNoSelect),
		Excluded:   excluded,
	}
}

// specialUse maps a listed folder to its neutral role: SPECIAL-USE
// attributes first (authoritative, localization-proof), well-known
// names only as the fallback for servers that do not advertise
// them. Virtual system views (\All, \Important, \Flagged) are
// classified and marked excluded — they duplicate real folders.
// All-mail is never the archive role; on label-based servers it is
// only the archive *target* (see resolveSpecial).
func specialUse(data *imap.ListData, providerKind string) (mail.SpecialUse, bool) {
	for _, attr := range data.Attrs {
		switch attr {
		case imap.MailboxAttrAll:
			return mail.SpecialAll, true
		case imap.MailboxAttrImportant:
			return mail.SpecialImportant, true
		case imap.MailboxAttrFlagged:
			return mail.SpecialFlagged, true
		case imap.MailboxAttrSent:
			return mail.SpecialSent, false
		case imap.MailboxAttrDrafts:
			return mail.SpecialDrafts, false
		case imap.MailboxAttrTrash:
			return mail.SpecialTrash, false
		case imap.MailboxAttrJunk:
			return mail.SpecialJunk, false
		case imap.MailboxAttrArchive:
			return mail.SpecialArchive, false
		}
	}
	name := strings.ToLower(data.Mailbox)
	leaf := name
	if data.Delim != 0 {
		if idx := strings.LastIndex(name, string(data.Delim)); idx >= 0 {
			leaf = name[idx+len(string(data.Delim)):]
		}
	}
	// Label-system folders live under a bracketed system prefix;
	// their localized leaf names are system views, not user folders.
	labelSystem := providerKind == "gmail" ||
		strings.HasPrefix(name, "[gmail]/") ||
		strings.HasPrefix(name, "[google mail]/")
	switch leaf {
	case "inbox":
		return mail.SpecialInbox, false
	case "sent", "sent messages", "sent items", "已发送", "已发送邮件", "已发邮件":
		return mail.SpecialSent, false
	case "drafts", "draft", "草稿", "草稿箱":
		return mail.SpecialDrafts, false
	case "trash", "deleted", "deleted messages", "deleted items", "垃圾箱", "已删除", "已删除邮件":
		return mail.SpecialTrash, false
	case "junk", "spam", "junk e-mail", "垃圾邮件":
		return mail.SpecialJunk, false
	case "archive", "archives", "归档":
		return mail.SpecialArchive, false
	case "all mail", "所有邮件", "全部邮件":
		if labelSystem {
			return mail.SpecialAll, true
		}
	case "important", "重要", "重要邮件":
		if labelSystem {
			return mail.SpecialImportant, true
		}
	case "starred", "已加星标", "星标邮件", "星标":
		if labelSystem {
			return mail.SpecialFlagged, true
		}
	}
	return mail.SpecialNone, false
}
