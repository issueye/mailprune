package provider

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/fakemail"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestIMAPThroughSOCKS5: login tunnels through an authenticated
// SOCKS5 proxy; the target hostname travels unresolved (domain
// ATYP) so DNS happens at the proxy.
func TestIMAPThroughSOCKS5(t *testing.T) {
	imapFake, imapTLS := fakemail.NewIMAP(t, false)
	_, iport := imapFake.HostPort()
	proxy := fakemail.NewSOCKS5(t, "proxy-user", "proxy-pass")
	phost, pport := proxy.HostPort()

	g := &Generic{Timeout: 5 * time.Second, TLSConfig: imapTLS}
	folders, err := g.TestIMAP(context.Background(), mail.Settings{
		Email: imapFake.User, IMAPHost: "localhost", IMAPPort: iport,
		IMAPSecurity: mail.SecurityTLS,
		Proxy: mail.Proxy{Kind: mail.ProxySOCKS5, Host: phost, Port: pport,
			Username: "proxy-user", Password: "proxy-pass"},
	}, imapFake.Pass)
	if err != nil {
		t.Fatalf("TestIMAP via SOCKS5: %v", err)
	}
	if len(folders) == 0 {
		t.Fatal("no folders via SOCKS5")
	}
	targets := proxy.Targets()
	if len(targets) != 1 || targets[0] != fmt.Sprintf("localhost:%d", iport) {
		t.Fatalf("proxy targets = %v, want [localhost:%d]", targets, iport)
	}
	if types := proxy.AddrTypes(); len(types) != 1 || types[0] != 0x03 {
		t.Fatalf("SOCKS5 addr types = %v, want [3] (domain, remote DNS)", types)
	}
	if users := proxy.Users(); len(users) != 1 || users[0] != "proxy-user" {
		t.Fatalf("proxy auth users = %v", users)
	}
}

// TestSMTPSendThroughHTTPConnect: submission tunnels through an
// authenticated HTTP CONNECT proxy with the hostname unresolved.
func TestSMTPSendThroughHTTPConnect(t *testing.T) {
	smtpFake, smtpTLS := fakemail.NewSMTP(t, false, "PLAIN LOGIN")
	_, sport := smtpFake.HostPort()
	proxy := fakemail.NewHTTPConnect(t, "proxy-user", "proxy-pass")
	phost, pport := proxy.HostPort()

	g := &Generic{Timeout: 5 * time.Second, TLSConfig: smtpTLS}
	raw := []byte("From: user@example.com\r\nTo: rcpt@example.com\r\nSubject: via proxy\r\n\r\nbody\r\n")
	err := g.Send(context.Background(), mail.Settings{
		Email: smtpFake.User, SMTPHost: "localhost", SMTPPort: sport,
		SMTPSecurity: mail.SecurityTLS,
		Proxy: mail.Proxy{Kind: mail.ProxyHTTP, Host: phost, Port: pport,
			Username: "proxy-user", Password: "proxy-pass"},
	}, smtpFake.Pass, smtpFake.User, []string{"rcpt@example.com"}, raw)
	if err != nil {
		t.Fatalf("Send via HTTP CONNECT: %v", err)
	}
	if subs := smtpFake.Submissions(); len(subs) != 1 {
		t.Fatalf("submissions = %d, want 1", len(subs))
	}
	targets := proxy.Targets()
	if len(targets) != 1 || targets[0] != fmt.Sprintf("localhost:%d", sport) {
		t.Fatalf("proxy targets = %v, want [localhost:%d]", targets, sport)
	}
	if users := proxy.Users(); len(users) != 1 || users[0] != "proxy-user" {
		t.Fatalf("proxy auth users = %v", users)
	}
}

// TestProxyFailureNeverFallsBackDirect: wrong proxy credentials and
// an unreachable proxy both fail the connection — the mail server
// (directly reachable!) must see zero logins, proving no silent
// direct retry leaked around the proxy.
func TestProxyFailureNeverFallsBackDirect(t *testing.T) {
	imapFake, imapTLS := fakemail.NewIMAP(t, false)
	ihost, iport := imapFake.HostPort()
	proxy := fakemail.NewSOCKS5(t, "proxy-user", "proxy-pass")
	phost, pport := proxy.HostPort()
	g := &Generic{Timeout: 5 * time.Second, TLSConfig: imapTLS}
	base := mail.Settings{
		Email: imapFake.User, IMAPHost: ihost, IMAPPort: iport,
		IMAPSecurity: mail.SecurityTLS,
	}

	badAuth := base
	badAuth.Proxy = mail.Proxy{Kind: mail.ProxySOCKS5, Host: phost, Port: pport,
		Username: "proxy-user", Password: "wrong-pass"}
	_, err := g.TestIMAP(context.Background(), badAuth, imapFake.Pass)
	if err == nil {
		t.Fatal("wrong proxy password should fail")
	}
	if !strings.Contains(err.Error(), "代理") || strings.Contains(err.Error(), "wrong-pass") {
		t.Fatalf("error should name the proxy without the password: %v", err)
	}
	if !IsConnectionError(err) {
		t.Fatalf("proxy failure should classify as connection error: %v", err)
	}

	// A port nothing listens on.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	down := base
	down.Proxy = mail.Proxy{Kind: mail.ProxyHTTP, Host: "127.0.0.1", Port: deadPort}
	if _, err := g.TestIMAP(context.Background(), down, imapFake.Pass); err == nil {
		t.Fatal("unreachable proxy should fail")
	}

	if got := imapFake.LoginCount(); got != 0 {
		t.Fatalf("server saw %d logins; proxy failure must never fall back direct", got)
	}
}

// TestProxyHTTPAuthRejected: a 407 from the CONNECT proxy surfaces
// as an auth hint, not a direct retry.
func TestProxyHTTPAuthRejected(t *testing.T) {
	smtpFake, smtpTLS := fakemail.NewSMTP(t, false, "PLAIN")
	shost, sport := smtpFake.HostPort()
	proxy := fakemail.NewHTTPConnect(t, "proxy-user", "proxy-pass")
	phost, pport := proxy.HostPort()
	g := &Generic{Timeout: 5 * time.Second, TLSConfig: smtpTLS}
	err := g.TestSMTP(context.Background(), mail.Settings{
		Email: smtpFake.User, SMTPHost: shost, SMTPPort: sport,
		SMTPSecurity: mail.SecurityTLS,
		Proxy: mail.Proxy{Kind: mail.ProxyHTTP, Host: phost, Port: pport,
			Username: "proxy-user", Password: "nope"},
	}, smtpFake.Pass)
	if err == nil || !strings.Contains(err.Error(), "407") {
		t.Fatalf("want 407 proxy error, got %v", err)
	}
	if strings.Contains(err.Error(), "nope") {
		t.Fatalf("error leaks proxy password: %v", err)
	}
}

// TestTestProxyGreeting: the settings-page probe tunnels, verifies
// TLS and reads the IMAP greeting.
func TestTestProxyGreeting(t *testing.T) {
	imapFake, imapTLS := fakemail.NewIMAP(t, false)
	_, iport := imapFake.HostPort()
	proxy := fakemail.NewSOCKS5(t, "", "")
	phost, pport := proxy.HostPort()
	g := &Generic{Timeout: 5 * time.Second, TLSConfig: imapTLS}
	greeting, err := g.TestProxy(context.Background(),
		mail.Proxy{Kind: mail.ProxySOCKS5, Host: phost, Port: pport},
		"localhost", iport, mail.SecurityTLS)
	if err != nil {
		t.Fatalf("TestProxy: %v", err)
	}
	if !strings.Contains(greeting, "OK") {
		t.Fatalf("greeting = %q, want IMAP OK line", greeting)
	}
}

// TestOAuthTokenThroughProxy: token refresh tunnels through the
// proxy; the token hostname is handed over unresolved.
func TestOAuthTokenThroughProxy(t *testing.T) {
	var gotForm string
	serverTLS, clientTLS := fakemail.TestTLS(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			gotForm = r.Form.Get("grant_type")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"at-1","expires_in":3600}`))
		}),
		TLSConfig: serverTLS,
	}
	go func() { _ = server.ServeTLS(ln, "", "") }()
	defer func() { _ = server.Close() }()
	// localhost in the URL so the proxy target proves the hostname
	// travels unresolved (the fake cert covers localhost).
	tokenURL := fmt.Sprintf("https://localhost:%d/token", ln.Addr().(*net.TCPAddr).Port)
	trust := clientTLS
	proxy := fakemail.NewHTTPConnect(t, "", "")
	phost, pport := proxy.HostPort()
	flow := &OAuthFlow{
		Config:    &OAuthConfig{TokenURL: tokenURL, Scopes: []string{"mail"}},
		Proxy:     mail.Proxy{Kind: mail.ProxyHTTP, Host: phost, Port: pport},
		TLSConfig: trust,
	}
	tokens, err := flow.Refresh(context.Background(), "gmail",
		OAuthCredentials{ClientID: "cid"}, "refresh-1")
	if err != nil {
		t.Fatalf("Refresh via proxy: %v", err)
	}
	if tokens.AccessToken != "at-1" || gotForm != "refresh_token" {
		t.Fatalf("tokens=%+v grant=%q", tokens, gotForm)
	}
	targets := proxy.Targets()
	if len(targets) != 1 || !strings.HasPrefix(targets[0], "localhost:") {
		t.Fatalf("proxy targets = %v, want [localhost:<port>]", targets)
	}
}
