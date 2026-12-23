package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/learningdog1/mailprune/internal/mail"
)

// Sender is the write side of an adapter: SMTP submission plus IMAP
// APPEND/expunge for the Sent and Drafts copies. The mailbox layer owns
// queueing and retry policy; the adapter owns the wire.
type Sender interface {
	// Send submits one raw message. Failures are *SendError with the
	// stage reached; Ambiguous means the DATA phase was interrupted
	// and delivery is unknown — callers must not auto-resend.
	Send(ctx context.Context, settings mail.Settings, secret string,
		from string, rcpts []string, raw []byte) error
	// Append stores raw in folder with flags, returning the new UID
	// (0 when the server does not report one).
	Append(ctx context.Context, settings mail.Settings, secret string,
		folder string, flags []string, raw []byte) (uint32, error)
	// DeleteMessage marks one UID deleted and expunges it.
	DeleteMessage(ctx context.Context, settings mail.Settings, secret string,
		folder string, uid uint32) error
}

// SendStage is how far an SMTP submission got.
type SendStage string

const (
	StageConnect SendStage = "connect"
	StageAuth    SendStage = "auth"
	StageMail    SendStage = "mail"
	StageRcpt    SendStage = "rcpt"
	StageData    SendStage = "data"
)

// SendError wraps a submission failure with its stage. Ambiguous is
// true only for the DATA phase: the server may have accepted the
// message before the connection broke.
type SendError struct {
	Stage     SendStage
	Ambiguous bool
	Err       error
}

func (e *SendError) Error() string { return e.Err.Error() }
func (e *SendError) Unwrap() error { return e.Err }

// IsAmbiguousSend reports whether err is a DATA-phase failure whose
// delivery outcome is unknown.
func IsAmbiguousSend(err error) bool {
	var sendErr *SendError
	return errors.As(err, &sendErr) && sendErr.Ambiguous
}

// IsConnectionSend reports whether a submission failed before any
// SMTP dialogue because the server could not be reached at all —
// the offline case that must not burn send attempts.
func IsConnectionSend(err error) bool {
	var sendErr *SendError
	return errors.As(err, &sendErr) && sendErr.Stage == StageConnect &&
		IsConnectionError(err)
}

// dialSMTP connects, upgrades and authenticates, reusing the same AUTH
// negotiation as the connection test.
func (g *Generic) dialSMTP(ctx context.Context, settings mail.Settings, secret string) (*smtp.Client, *session, error) {
	s, err := g.dial(ctx, settings, settings.SMTPHost, settings.SMTPPort, settings.SMTPSecurity)
	if err != nil {
		return nil, nil, fmt.Errorf("SMTP 连接失败（%w）: %v", ErrConnection, err)
	}
	var client *smtp.Client
	if settings.SMTPSecurity == mail.SecurityStartTLS {
		client, err = smtp.NewClientStartTLS(s.conn, g.tlsConfig(settings.SMTPHost))
		if err != nil {
			s.close()
			return nil, nil, fmt.Errorf("SMTP STARTTLS 失败（%w）: %v", ErrConnection, err)
		}
		if deadline, ok := s.ctx.Deadline(); ok {
			_ = s.conn.SetDeadline(deadline)
		}
	} else {
		client = smtp.NewClient(s.conn)
	}
	client.CommandTimeout = s.remaining()
	if err := client.Hello("mailprune.local"); err != nil {
		_ = client.Close()
		s.close()
		return nil, nil, fmt.Errorf("SMTP 问候失败: %w", err)
	}
	client.CommandTimeout = s.remaining()
	_, advertised := client.Extension("AUTH")
	var auth sasl.Client
	if settings.AuthKind == mail.AuthOAuth2 {
		// secret carries the access token on the OAuth path.
		if !strings.Contains(strings.ToUpper(advertised), "XOAUTH2") {
			_ = client.Close()
			s.close()
			return nil, nil, fmt.Errorf("SMTP 服务器未宣告 XOAUTH2，无法 OAuth 登录")
		}
		auth = &xoauth2Client{email: settings.Email, token: secret}
	} else {
		switch chooseAuthMechanism(advertised) {
		case "PLAIN":
			auth = sasl.NewPlainClient("", settings.Email, secret)
		case "LOGIN":
			auth = sasl.NewLoginClient(settings.Email, secret)
		default:
			_ = client.Close()
			s.close()
			if advertised == "" {
				return nil, nil, fmt.Errorf("SMTP 服务器未宣告 AUTH，无法登录")
			}
			return nil, nil, fmt.Errorf("SMTP 服务器只支持不支持的认证方式: %s", advertised)
		}
	}
	if err := client.Auth(auth); err != nil {
		_ = client.Close()
		s.close()
		return nil, nil, fmt.Errorf("SMTP 登录失败（%w）: %v", ErrAuthFailed, err)
	}
	return client, s, nil
}

// Send implements Sender. DATA is driven manually so the failure stage
// is known exactly: anything before DATA is safely retryable, a DATA
// failure is ambiguous and must never auto-resend.
func (g *Generic) Send(ctx context.Context, settings mail.Settings, secret string,
	from string, rcpts []string, raw []byte) error {
	client, s, err := g.dialSMTP(ctx, settings, secret)
	if err != nil {
		stage := StageConnect
		if isAuthError(err) {
			stage = StageAuth
		}
		return &SendError{Stage: stage, Err: err}
	}
	defer s.close()
	defer func() { _ = client.Close() }()

	client.CommandTimeout = s.remaining()
	if err := client.Mail(from, nil); err != nil {
		return &SendError{Stage: StageMail, Err: fmt.Errorf("SMTP 发件人被拒: %w", err)}
	}
	for _, rcpt := range rcpts {
		client.CommandTimeout = s.remaining()
		if err := client.Rcpt(rcpt, nil); err != nil {
			return &SendError{Stage: StageRcpt,
				Err: fmt.Errorf("SMTP 收件人 %s 被拒: %w", rcpt, err)}
		}
	}
	client.CommandTimeout = s.remaining()
	data, err := client.Data()
	if err != nil {
		// DATA refused before any bytes: not delivered, safe to retry.
		return &SendError{Stage: StageRcpt, Err: fmt.Errorf("SMTP DATA 被拒: %w", err)}
	}
	if _, err := data.Write(raw); err != nil {
		return &SendError{Stage: StageData, Ambiguous: true,
			Err: fmt.Errorf("SMTP 发送中断，投递结果不确定: %w", err)}
	}
	client.CommandTimeout = s.remaining()
	if err := data.Close(); err != nil {
		return &SendError{Stage: StageData, Ambiguous: true,
			Err: fmt.Errorf("SMTP 发送中断，投递结果不确定: %w", err)}
	}
	client.CommandTimeout = s.remaining()
	_ = client.Quit()
	return nil
}

func isAuthError(err error) bool {
	return IsAuthError(err) ||
		bytes.Contains([]byte(err.Error()), []byte("AUTH"))
}

// Append implements Sender via IMAP APPEND.
func (g *Generic) Append(ctx context.Context, settings mail.Settings, secret string,
	folder string, flags []string, raw []byte) (uint32, error) {
	client, s, err := g.dialIMAP(ctx, settings, secret, nil)
	if err != nil {
		return 0, err
	}
	defer s.close()
	defer func() { _ = client.Close() }()
	defer func() { _ = client.Logout().Wait() }()

	imapFlags := make([]imap.Flag, 0, len(flags))
	for _, flag := range flags {
		imapFlags = append(imapFlags, imap.Flag(flag))
	}
	cmd := client.Append(folder, int64(len(raw)), &imap.AppendOptions{Flags: imapFlags})
	if _, err := cmd.Write(raw); err != nil {
		return 0, fmt.Errorf("IMAP APPEND %s 失败: %w", folder, err)
	}
	if err := cmd.Close(); err != nil {
		return 0, fmt.Errorf("IMAP APPEND %s 失败: %w", folder, err)
	}
	data, err := cmd.Wait()
	if err != nil {
		return 0, fmt.Errorf("IMAP APPEND %s 失败: %w", folder, err)
	}
	return uint32(data.UID), nil
}

// DeleteMessage implements Sender: UID STORE \Deleted, then UID
// EXPUNGE. Without UIDPLUS it refuses before marking anything: a bare
// EXPUNGE would permanently remove every \Deleted message in the
// folder, including other clients' mail. The copy stays on the server
// and the caller surfaces the error.
func (g *Generic) DeleteMessage(ctx context.Context, settings mail.Settings, secret string,
	folder string, uid uint32) error {
	client, s, err := g.dialIMAP(ctx, settings, secret, nil)
	if err != nil {
		return err
	}
	defer s.close()
	defer func() { _ = client.Close() }()
	defer func() { _ = client.Logout().Wait() }()

	if !client.Caps().Has(imap.CapUIDPlus) {
		return fmt.Errorf("服务器不支持 UIDPLUS，拒绝裸 EXPUNGE 以免误删其他已删除邮件；%s 中的副本保留", folder)
	}
	if _, err := client.Select(folder, nil).Wait(); err != nil {
		return annotateSelectError(folder, err)
	}
	uidSet := imap.UIDSet{}
	uidSet.AddNum(imap.UID(uid))
	store := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true,
		Flags: []imap.Flag{imap.FlagDeleted}}
	if _, err := client.Store(uidSet, store, nil).Collect(); err != nil {
		return fmt.Errorf("IMAP 标记删除失败: %w", err)
	}
	if err := client.UIDExpunge(uidSet).Close(); err != nil {
		return fmt.Errorf("IMAP EXPUNGE 失败: %w", err)
	}
	return nil
}
