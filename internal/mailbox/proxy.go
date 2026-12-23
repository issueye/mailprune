package mailbox

import (
	"context"
	"fmt"
	"strings"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/store"
)

// Network proxy resolution (P17). Stored settings carry the mode
// (inherit/direct/custom) and, for custom, the endpoint without its
// password. Right before any connection the mailbox layer resolves
// the effective proxy — password decrypted only then — and rewrites
// Settings.Proxy; the provider layer dials through it or, when it
// is the zero value, directly. A configured proxy that fails is a
// connection failure, never a silent direct retry.

// resolveProxy rewrites settings.Proxy to the effective proxy for
// one account (accountID 0 = not stored yet: a typed custom password
// rides in settings, an empty one means no password). For a stored
// account an empty custom password keeps the stored one.
func (s *Service) resolveProxy(settings mail.Settings, accountID int64) (mail.Settings, error) {
	switch settings.ProxyMode {
	case mail.ProxyDirect:
		settings.Proxy = mail.Proxy{}
	case mail.ProxyCustom:
		if settings.Proxy.Password == "" && accountID != 0 {
			password, err := s.store.ProxyPassword(accountID)
			if err != nil {
				return settings, err
			}
			settings.Proxy.Password = password
		}
	default: // inherit (and empty, pre-P17 rows)
		global, err := s.store.GlobalProxyForConnection()
		if err != nil {
			return settings, err
		}
		settings.Proxy = global
	}
	return settings, nil
}

// getConnAccount fetches an account ready to connect: Settings
// carries the effective proxy (password decrypted). Connection
// paths must use this instead of store.GetAccount, whose Settings
// is display-safe (no proxy password, unresolved mode). The result
// must not be returned to the UI or logged whole.
func (s *Service) getConnAccount(accountID int64) (store.Account, error) {
	account, err := s.store.GetAccount(accountID)
	if err != nil {
		return account, err
	}
	account.Settings, err = s.resolveProxy(account.Settings, accountID)
	return account, err
}

// GlobalProxy returns the global proxy for display: endpoint plus
// password mask, never the password. Zero proxy means direct.
func (s *Service) GlobalProxy() (mail.Proxy, string, error) {
	return s.store.GlobalProxy()
}

// SetGlobalProxy validates and stores the global proxy (zero value
// = direct). An empty password keeps the stored one. Workers are
// woken so the new routing applies to the next sync round; in-flight
// connections finish on the old route.
func (s *Service) SetGlobalProxy(p mail.Proxy) error {
	if p.Enabled() || p.Kind != "" || p.Host != "" {
		validated, err := validateProxy(p)
		if err != nil {
			return err
		}
		p = validated
	} else {
		p = mail.Proxy{}
	}
	if err := s.store.SetGlobalProxy(p); err != nil {
		return err
	}
	s.log.Info("Global proxy updated", map[string]any{
		"kind": string(p.Kind), "host": p.Host, "port": p.Port})
	if accounts, err := s.store.ListAccounts(); err == nil {
		for _, account := range accounts {
			if account.Enabled {
				s.ensureWorker(account.ID)
				s.kickWorker(account.ID)
			}
		}
	}
	return nil
}

// proxyTester is the adapter capability behind TestProxy; the
// generic adapter implements it, test doubles may not.
type proxyTester interface {
	TestProxy(ctx context.Context, p mail.Proxy, host string, port int, security mail.Security) (string, error)
}

// TestProxy verifies a proxy end to end against a target IMAP
// endpoint: tunnel, TLS verification (implicit TLS), greeting. An
// empty password falls back to the stored global password when the
// endpoint matches the saved global proxy, so re-testing the saved
// configuration works without retyping it. Failure names the proxy
// step; nothing falls back to a direct dial.
func (s *Service) TestProxy(ctx context.Context, p mail.Proxy, targetHost string, targetPort int, security mail.Security) (string, error) {
	p, err := validateProxy(p)
	if err != nil {
		return "", err
	}
	targetHost = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(targetHost)), ".")
	if err := validateHost(targetHost); err != nil {
		return "", fmt.Errorf("测试目标地址不正确：%v", err)
	}
	if targetPort < 1 || targetPort > 65535 {
		return "", fmt.Errorf("测试目标端口须在 1–65535 之间")
	}
	if security == "" {
		security = mail.SecurityTLS
	}
	if security != mail.SecurityTLS && security != mail.SecurityStartTLS {
		return "", fmt.Errorf("测试目标安全模式须为 TLS 或 STARTTLS")
	}
	if p.Password == "" {
		if global, err := s.store.GlobalProxyForConnection(); err == nil &&
			global.Kind == p.Kind && global.Host == p.Host &&
			global.Port == p.Port && global.Username == p.Username {
			p.Password = global.Password
		}
	}
	tester, ok := s.tester.(proxyTester)
	if !ok {
		// The generic adapter is the production tester; fall back to
		// it directly so the settings test always works.
		tester = provider.NewGeneric()
	}
	return tester.TestProxy(ctx, p, targetHost, targetPort, security)
}
