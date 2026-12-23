package provider

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/fakemail"
	"github.com/learningdog1/mailprune/internal/mail"
)

// QQ discards commands raced ahead of its greeting; the client
// must WaitGreeting before LOGIN or the login vanishes (EOF).
func TestLoginWaitsForGreeting(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	fake.SetGreetingDelay(300 * time.Millisecond)
	host, port := fake.HostPort()
	g := &Generic{Timeout: 5 * time.Second, TLSConfig: clientTLS}
	if _, err := g.TestIMAP(context.Background(), mail.Settings{
		Email: fake.User, IMAPHost: host, IMAPPort: port, IMAPSecurity: mail.SecurityTLS,
	}, fake.Pass); err != nil {
		t.Fatalf("TestIMAP with slow greeting: %v", err)
	}
}

// QQ also demands the ID handshake before SELECT (Unsafe Login);
// the qq preset must send it like 163/126.
func TestQQPresetSendsIDHandshake(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	fake.SetRequireID(true)
	host, port := fake.HostPort()
	g := &Generic{Timeout: 5 * time.Second, TLSConfig: clientTLS}
	settings := mail.Settings{
		ProviderKind: "qq", Email: fake.User,
		IMAPHost: host, IMAPPort: port, IMAPSecurity: mail.SecurityTLS,
	}
	if !needsIDHandshake(settings) {
		t.Fatal("qq preset should need ID handshake")
	}
	if _, err := g.TestIMAP(context.Background(), settings, fake.Pass); err != nil {
		t.Fatalf("TestIMAP qq preset: %v", err)
	}
	if fake.IDCount() == 0 {
		t.Fatal("ID handshake was not sent for qq preset")
	}
}

// A LOGIN NO followed by an immediate disconnect must surface the
// server's NO text plus the auth-code hint, not a bare EOF.
func TestLoginNoPreservesServerText(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	fake.SetDropAfterLoginNo(true)
	host, port := fake.HostPort()
	g := &Generic{Timeout: 5 * time.Second, TLSConfig: clientTLS}
	_, err := g.TestIMAP(context.Background(), mail.Settings{
		ProviderKind: "qq", Email: fake.User,
		IMAPHost: host, IMAPPort: port, IMAPSecurity: mail.SecurityTLS,
	}, "wrong-code")
	if err == nil {
		t.Fatal("wrong auth code should fail")
	}
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("err = %v, want ErrAuthFailed", err)
	}
	for _, want := range []string{"bad credentials", "授权码", "开启 IMAP"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, want containing %q", err, want)
		}
	}
}

// A dropped session with no NO is a connection failure, not an
// auth rejection.
func TestLoginEOFIsConnectionError(t *testing.T) {
	err := loginError(mail.Settings{ProviderKind: "qq"}, io.ErrUnexpectedEOF)
	if !errors.Is(err, ErrConnection) || errors.Is(err, ErrAuthFailed) {
		t.Fatalf("err = %v, want ErrConnection only", err)
	}
	if !strings.Contains(err.Error(), "unexpected EOF") {
		t.Fatalf("err = %q, want original EOF text kept", err)
	}
}
