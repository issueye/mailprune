package provider

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/fakemail"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestConnectionAgainstFakeServers runs the real protocol paths: IMAP
// implicit TLS login + LIST, SMTP STARTTLS with LOGIN-only AUTH (the
// combination that used to fail), and SMTP implicit TLS with PLAIN.
func TestConnectionAgainstFakeServers(t *testing.T) {
	imapFake, imapTLS := fakemail.NewIMAP(t, false)
	imapFake.Append("INBOX", "From: a@example.com\r\nSubject: hi\r\n\r\nbody\r\n")
	ihost, iport := imapFake.HostPort()

	g := &Generic{Timeout: 5 * time.Second, TLSConfig: imapTLS}
	folders, err := g.TestIMAP(context.Background(), mail.Settings{
		Email: imapFake.User, IMAPHost: ihost, IMAPPort: iport, IMAPSecurity: mail.SecurityTLS,
	}, imapFake.Pass)
	if err != nil {
		t.Fatalf("TestIMAP: %v", err)
	}
	var inbox, sent bool
	for _, f := range folders {
		if f.Name == "INBOX" && f.Special == mail.SpecialInbox {
			inbox = true
		}
		if f.Name == "Sent" && f.Special == mail.SpecialSent {
			sent = true
		}
	}
	if !inbox || !sent {
		t.Fatalf("folders = %+v, want INBOX/inbox and Sent/sent", folders)
	}

	// Wrong password is refused, not saved over.
	if _, err := g.TestIMAP(context.Background(), mail.Settings{
		Email: imapFake.User, IMAPHost: ihost, IMAPPort: iport, IMAPSecurity: mail.SecurityTLS,
	}, "wrong"); err == nil {
		t.Fatal("TestIMAP with wrong password should fail")
	}

	// SMTP STARTTLS, server advertises LOGIN only.
	smtpFake, smtpTLS := fakemail.NewSMTP(t, true, "LOGIN")
	shost, sport := smtpFake.HostPort()
	g2 := &Generic{Timeout: 5 * time.Second, TLSConfig: smtpTLS}
	if err := g2.TestSMTP(context.Background(), mail.Settings{
		Email: smtpFake.User, SMTPHost: shost, SMTPPort: sport, SMTPSecurity: mail.SecurityStartTLS,
	}, smtpFake.Pass); err != nil {
		t.Fatalf("TestSMTP STARTTLS+LOGIN: %v", err)
	}
	if smtpFake.AuthUsed != "LOGIN" {
		t.Fatalf("auth mechanism = %q, want LOGIN", smtpFake.AuthUsed)
	}

	// SMTP implicit TLS, PLAIN preferred when both are offered.
	smtpFake2, smtpTLS2 := fakemail.NewSMTP(t, false, "PLAIN LOGIN")
	shost2, sport2 := smtpFake2.HostPort()
	g3 := &Generic{Timeout: 5 * time.Second, TLSConfig: smtpTLS2}
	if err := g3.TestSMTP(context.Background(), mail.Settings{
		Email: smtpFake2.User, SMTPHost: shost2, SMTPPort: sport2, SMTPSecurity: mail.SecurityTLS,
	}, smtpFake2.Pass); err != nil {
		t.Fatalf("TestSMTP TLS+PLAIN: %v", err)
	}
	if smtpFake2.AuthUsed != "PLAIN" {
		t.Fatalf("auth mechanism = %q, want PLAIN", smtpFake2.AuthUsed)
	}
}

// TestIMAPStartTLS covers the IMAP STARTTLS upgrade path.
func TestIMAPStartTLS(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, true)
	host, port := fake.HostPort()
	g := &Generic{Timeout: 5 * time.Second, TLSConfig: clientTLS}
	folders, err := g.TestIMAP(context.Background(), mail.Settings{
		Email: fake.User, IMAPHost: host, IMAPPort: port, IMAPSecurity: mail.SecurityStartTLS,
	}, fake.Pass)
	if err != nil {
		t.Fatalf("TestIMAP STARTTLS: %v", err)
	}
	if len(folders) == 0 {
		t.Fatal("no folders over STARTTLS")
	}
}

// TestTimeoutIsReal: a server that accepts and then stalls must fail
// inside the budget, not hang.
func TestTimeoutIsReal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			time.Sleep(10 * time.Second) // never greet
		}
	}()
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port := 0
	for _, c := range portStr {
		port = port*10 + int(c-'0')
	}
	g := &Generic{Timeout: 300 * time.Millisecond}
	start := time.Now()
	_, err = g.TestIMAP(context.Background(), mail.Settings{
		Email: "user@example.com", IMAPHost: host, IMAPPort: port, IMAPSecurity: mail.SecurityTLS,
	}, "secret")
	if err == nil {
		t.Fatal("stalled server should error")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("took %v, timeout not enforced", elapsed)
	}

	// Caller cancellation also unblocks.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	g2 := &Generic{Timeout: time.Minute}
	start = time.Now()
	_, err = g2.TestIMAP(ctx, mail.Settings{
		Email: "user@example.com", IMAPHost: host, IMAPPort: port, IMAPSecurity: mail.SecurityTLS,
	}, "secret")
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("cancel: err=%v elapsed=%v", err, time.Since(start))
	}
}

func TestChooseAuthMechanism(t *testing.T) {
	cases := map[string]string{
		"PLAIN LOGIN": "PLAIN",
		"LOGIN":       "LOGIN",
		"login plain": "PLAIN",
		"XOAUTH2":     "",
		"":            "",
	}
	for advertised, want := range cases {
		if got := chooseAuthMechanism(advertised); got != want {
			t.Errorf("chooseAuthMechanism(%q) = %q, want %q", advertised, got, want)
		}
	}
	if strings.Contains(chooseAuthMechanism("LOGIN"), "PLAIN") {
		t.Fatal("LOGIN-only must not pick PLAIN")
	}
}
