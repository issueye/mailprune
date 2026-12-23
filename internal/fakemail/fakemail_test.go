package fakemail

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

type rawConn struct {
	conn net.Conn
	r    *bufio.Reader
}

func dialRaw(t *testing.T, addr string) *rawConn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	return &rawConn{conn: conn, r: bufio.NewReader(conn)}
}

func dialRawTLS(t *testing.T, addr string, cfg *tls.Config) *rawConn {
	t.Helper()
	cfg = cfg.Clone()
	cfg.ServerName = "127.0.0.1"
	conn, err := tls.Dial("tcp", addr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	return &rawConn{conn: conn, r: bufio.NewReader(conn)}
}

func (c *rawConn) send(line string) {
	_, _ = fmt.Fprintf(c.conn, "%s\r\n", line)
}

// readUntil reads lines until one contains want (or the deadline hits).
func (c *rawConn) readUntil(t *testing.T, want string) string {
	t.Helper()
	var got strings.Builder
	for {
		line, err := c.r.ReadString('\n')
		got.WriteString(line)
		if strings.Contains(line, want) {
			return got.String()
		}
		if err != nil {
			t.Fatalf("waiting for %q, got %q (%v)", want, got.String(), err)
		}
	}
}

// TestIMAPAuthOrderEnforced: a STARTTLS server greets with
// STARTTLS/LOGINDISABLED, refuses LOGIN before the upgrade and
// mailbox commands before authentication, like a real server.
func TestIMAPAuthOrderEnforced(t *testing.T) {
	fake, clientTLS := NewIMAP(t, true)
	host, port := fake.HostPort()
	c := dialRaw(t, fmt.Sprintf("%s:%d", host, port))
	greeting := c.readUntil(t, "fake ready")
	if !strings.Contains(greeting, "STARTTLS") ||
		!strings.Contains(greeting, "LOGINDISABLED") {
		t.Fatalf("greeting caps = %q, want STARTTLS + LOGINDISABLED", greeting)
	}
	c.send("a1 LOGIN " + fake.User + " " + fake.Pass)
	if got := c.readUntil(t, "a1 "); !strings.Contains(got, "a1 NO") {
		t.Fatalf("LOGIN before STARTTLS = %q, want NO", got)
	}
	c.send("a2 LIST \"\" \"*\"")
	if got := c.readUntil(t, "a2 "); !strings.Contains(got, "a2 NO") {
		t.Fatalf("LIST before auth = %q, want NO", got)
	}
	c.send("a3 STARTTLS")
	c.readUntil(t, "a3 OK")
	cfg := clientTLS.Clone()
	cfg.ServerName = "127.0.0.1"
	tlsConn := tls.Client(c.conn, cfg)
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("STARTTLS handshake: %v", err)
	}
	c.conn, c.r = tlsConn, bufio.NewReader(tlsConn)
	c.send("a4 CAPABILITY")
	caps := c.readUntil(t, "a4 OK")
	if strings.Contains(caps, "LOGINDISABLED") || strings.Contains(caps, "STARTTLS") {
		t.Fatalf("caps after STARTTLS = %q, want neither STARTTLS nor LOGINDISABLED", caps)
	}
	c.send("a5 SELECT INBOX")
	if got := c.readUntil(t, "a5 "); !strings.Contains(got, "a5 NO") {
		t.Fatalf("SELECT before auth = %q, want NO", got)
	}
	c.send("a6 APPEND INBOX {4}")
	if got := c.readUntil(t, "a6 "); !strings.Contains(got, "a6 NO") {
		t.Fatalf("APPEND before auth = %q, want NO", got)
	}
	c.send("a7 LOGIN " + fake.User + " " + fake.Pass)
	c.readUntil(t, "a7 OK")
	c.send("a8 LIST \"\" \"*\"")
	list := c.readUntil(t, "a8 OK")
	if !strings.Contains(list, "INBOX") {
		t.Fatalf("LIST after auth = %q", list)
	}
}

// TestIMAPCapabilitySwitches: NoIdle/NoUIDPlus/NoMove drop exactly
// those capabilities from the greeting.
func TestIMAPCapabilitySwitches(t *testing.T) {
	fake, clientTLS := NewIMAP(t, false)
	fake.SetNoIdle(true)
	fake.SetNoUIDPlus(true)
	fake.SetNoMove(true)
	host, port := fake.HostPort()
	c := dialRawTLS(t, fmt.Sprintf("%s:%d", host, port), clientTLS)
	greeting := c.readUntil(t, "fake ready")
	for _, gone := range []string{"IDLE", "UIDPLUS", "MOVE"} {
		if strings.Contains(greeting, gone) {
			t.Fatalf("greeting %q still advertises %s", greeting, gone)
		}
	}
	// UID EXPUNGE is refused without UIDPLUS; IDLE likewise.
	c.send("b1 LOGIN " + fake.User + " " + fake.Pass)
	c.readUntil(t, "b1 OK")
	c.send("b2 SELECT INBOX")
	c.readUntil(t, "b2 OK")
	c.send("b3 UID EXPUNGE 1")
	if got := c.readUntil(t, "b3 "); !strings.Contains(got, "b3 BAD") {
		t.Fatalf("UID EXPUNGE without UIDPLUS = %q, want BAD", got)
	}
	c.send("b4 IDLE")
	if got := c.readUntil(t, "b4 "); !strings.Contains(got, "b4 BAD") {
		t.Fatalf("IDLE without capability = %q, want BAD", got)
	}
}

// TestSMTPAuthOrderEnforced: AUTH before STARTTLS and MAIL before AUTH
// are refused with 530.
func TestSMTPAuthOrderEnforced(t *testing.T) {
	fake, clientTLS := NewSMTP(t, true, "PLAIN LOGIN")
	host, port := fake.HostPort()
	c := dialRaw(t, fmt.Sprintf("%s:%d", host, port))
	c.readUntil(t, "220")
	c.send("EHLO test.local")
	ehlo := c.readUntil(t, "250 OK")
	if !strings.Contains(ehlo, "STARTTLS") || strings.Contains(ehlo, "AUTH") {
		t.Fatalf("EHLO before TLS = %q, want STARTTLS and no AUTH", ehlo)
	}
	plain := base64.StdEncoding.EncodeToString(
		[]byte("\x00" + fake.User + "\x00" + fake.Pass))
	c.send("AUTH PLAIN " + plain)
	if got := c.readUntil(t, "530"); !strings.Contains(got, "530") {
		t.Fatalf("AUTH before STARTTLS = %q, want 530", got)
	}
	c.send("STARTTLS")
	c.readUntil(t, "220")
	cfg := clientTLS.Clone()
	cfg.ServerName = "127.0.0.1"
	tlsConn := tls.Client(c.conn, cfg)
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("STARTTLS handshake: %v", err)
	}
	c.conn, c.r = tlsConn, bufio.NewReader(tlsConn)
	c.send("EHLO test.local")
	ehlo = c.readUntil(t, "250 OK")
	if !strings.Contains(ehlo, "AUTH") {
		t.Fatalf("EHLO after TLS = %q, want AUTH", ehlo)
	}
	c.send("MAIL FROM:<" + fake.User + ">")
	if got := c.readUntil(t, "530"); !strings.Contains(got, "530") {
		t.Fatalf("MAIL before AUTH = %q, want 530", got)
	}
	c.send("AUTH PLAIN " + plain)
	c.readUntil(t, "235")
	c.send("MAIL FROM:<" + fake.User + ">")
	c.readUntil(t, "250 OK")
}
