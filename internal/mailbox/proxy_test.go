package mailbox

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/fakemail"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
)

// TestProxyResolution: inherit follows the global proxy, direct
// overrides it, custom uses the account's own (password decrypted
// only on the connection path).
func TestProxyResolution(t *testing.T) {
	svc := newService(t, &fakeTester{})
	global := mail.Proxy{Kind: mail.ProxySOCKS5, Host: "127.0.0.1", Port: 1080,
		Username: "gu", Password: "global-pass"}
	if err := svc.SetGlobalProxy(global); err != nil {
		t.Fatal(err)
	}

	inherit, err := svc.resolveProxy(mail.Settings{ProxyMode: mail.ProxyInherit}, 0)
	if err != nil || inherit.Proxy.Host != "127.0.0.1" || inherit.Proxy.Password != "global-pass" {
		t.Fatalf("inherit = %+v err %v", inherit.Proxy, err)
	}
	direct, err := svc.resolveProxy(mail.Settings{ProxyMode: mail.ProxyDirect}, 0)
	if err != nil || direct.Proxy.Enabled() {
		t.Fatalf("direct = %+v err %v", direct.Proxy, err)
	}

	// Custom account: stored password fills in on resolve.
	input := AccountInput{
		Settings: mail.Settings{Email: "user@qq.com", ProviderKind: "qq",
			ProxyMode: mail.ProxyCustom,
			Proxy: mail.Proxy{Kind: mail.ProxyHTTP, Host: "proxy.local", Port: 8080,
				Username: "cu", Password: "custom-pass"}},
		Secret: "auth-code",
	}
	account, _, err := svc.AddAccount(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if account.Settings.Proxy.Password != "" || account.ProxyPasswordMask == "" {
		t.Fatalf("saved account leaks proxy password: %+v", account.Settings.Proxy)
	}
	conn, err := svc.getConnAccount(account.ID)
	if err != nil || conn.Settings.Proxy.Kind != mail.ProxyHTTP ||
		conn.Settings.Proxy.Password != "custom-pass" {
		t.Fatalf("conn account proxy = %+v err %v", conn.Settings.Proxy, err)
	}
}

// TestProxyValidation: malformed proxy settings are refused with
// clear messages before any connection attempt.
func TestProxyValidation(t *testing.T) {
	svc := newService(t, &fakeTester{})
	for _, tc := range []struct {
		name  string
		proxy mail.Proxy
	}{
		{"bad kind", mail.Proxy{Kind: "socks4", Host: "127.0.0.1", Port: 1080}},
		{"scheme in host", mail.Proxy{Kind: mail.ProxySOCKS5, Host: "socks5://127.0.0.1", Port: 1080}},
		{"host with port", mail.Proxy{Kind: mail.ProxySOCKS5, Host: "127.0.0.1:1080", Port: 1080}},
		{"port zero", mail.Proxy{Kind: mail.ProxySOCKS5, Host: "127.0.0.1"}},
		{"port too big", mail.Proxy{Kind: mail.ProxySOCKS5, Host: "127.0.0.1", Port: 70000}},
		{"password without user", mail.Proxy{Kind: mail.ProxyHTTP, Host: "127.0.0.1", Port: 8080, Password: "x"}},
	} {
		if err := svc.SetGlobalProxy(tc.proxy); err == nil {
			t.Errorf("%s: SetGlobalProxy should fail", tc.name)
		}
		input := AccountInput{
			Settings: mail.Settings{Email: "user@qq.com", ProviderKind: "qq",
				ProxyMode: mail.ProxyCustom, Proxy: tc.proxy},
			Secret: "auth-code",
		}
		if _, err := svc.TestConnection(context.Background(), input); err == nil {
			t.Errorf("%s: TestConnection should fail validation", tc.name)
		}
	}
}

// TestConnectionThroughGlobalProxy: an inherit-mode account's
// connection test really tunnels through the global proxy (fake
// IMAP/SMTP + fake SOCKS5), and a dead global proxy fails the test
// instead of falling back direct.
func TestConnectionThroughGlobalProxy(t *testing.T) {
	imapFake, imapTLS := fakemail.NewIMAP(t, false)
	smtpFake, _ := fakemail.NewSMTP(t, false, "PLAIN")
	ihost, iport := imapFake.HostPort()
	shost, sport := smtpFake.HostPort()
	proxy := fakemail.NewSOCKS5(t, "", "")
	phost, pport := proxy.HostPort()

	svc := newService(t, &fakeTester{})
	svc.tester = &provider.Generic{Timeout: 5 * time.Second, TLSConfig: imapTLS}
	if err := svc.SetGlobalProxy(mail.Proxy{Kind: mail.ProxySOCKS5, Host: phost, Port: pport}); err != nil {
		t.Fatal(err)
	}
	input := AccountInput{
		Settings: mail.Settings{Email: imapFake.User, ProviderKind: "manual",
			IMAPHost: ihost, IMAPPort: iport, IMAPSecurity: mail.SecurityTLS,
			SMTPHost: shost, SMTPPort: sport, SMTPSecurity: mail.SecurityTLS,
			ProxyMode: mail.ProxyInherit},
		Secret: imapFake.Pass,
	}
	if _, err := svc.TestConnection(context.Background(), input); err != nil {
		t.Fatalf("TestConnection via global proxy: %v", err)
	}
	if len(proxy.Targets()) != 2 {
		t.Fatalf("proxy targets = %v, want IMAP+SMTP", proxy.Targets())
	}

	// Dead proxy: explicit failure, no direct fallback logins.
	logins := imapFake.LoginCount()
	if err := svc.SetGlobalProxy(mail.Proxy{Kind: mail.ProxySOCKS5, Host: "127.0.0.1", Port: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.TestConnection(context.Background(), input); err == nil ||
		!strings.Contains(err.Error(), "代理") {
		t.Fatalf("dead proxy should fail naming the proxy, got %v", err)
	}
	if got := imapFake.LoginCount(); got != logins {
		t.Fatalf("logins %d -> %d: fell back direct", logins, got)
	}

	// Direct mode bypasses the (dead) global proxy.
	input.Settings.ProxyMode = mail.ProxyDirect
	if _, err := svc.TestConnection(context.Background(), input); err != nil {
		t.Fatalf("direct mode should ignore global proxy: %v", err)
	}
}

// TestMailboxTestProxy: the settings probe reads a greeting through
// the proxy and reuses the saved global password when re-testing.
func TestMailboxTestProxy(t *testing.T) {
	imapFake, imapTLS := fakemail.NewIMAP(t, false)
	_, iport := imapFake.HostPort()
	proxy := fakemail.NewSOCKS5(t, "u", "p")
	phost, pport := proxy.HostPort()
	svc := newService(t, &fakeTester{})
	svc.tester = &provider.Generic{Timeout: 5 * time.Second, TLSConfig: imapTLS}
	saved := mail.Proxy{Kind: mail.ProxySOCKS5, Host: phost, Port: pport,
		Username: "u", Password: "p"}
	if err := svc.SetGlobalProxy(saved); err != nil {
		t.Fatal(err)
	}
	// Empty password: stored one fills in for the same endpoint.
	saved.Password = ""
	greeting, err := svc.TestProxy(context.Background(), saved, "localhost", iport, mail.SecurityTLS)
	if err != nil || !strings.Contains(greeting, "OK") {
		t.Fatalf("TestProxy greeting=%q err=%v", greeting, err)
	}
}
