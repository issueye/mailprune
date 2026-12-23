package fakemail

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Fake SOCKS5 / HTTP CONNECT proxies for proxy integration tests.
// They record every tunnel target (and auth username) so tests can
// prove traffic went through the proxy with the hostname unresolved,
// then relay bytes to the real target.

type fakeProxy struct {
	ln net.Listener

	mu       sync.Mutex
	targets  []string // host:port as requested by the client
	users    []string // auth usernames presented
	atyp     []byte   // SOCKS5 address types seen
	username string   // required credentials; empty = no auth
	password string
}

func newFakeProxy(t *testing.T, username, password string, serve func(*fakeProxy, net.Conn)) *fakeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProxy{ln: ln, username: username, password: password}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(p, conn)
		}
	}()
	return p
}

// HostPort is the proxy endpoint to configure in the client.
func (p *fakeProxy) HostPort() (string, int) {
	addr := p.ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port
}

// Targets returns the tunnel targets in request order.
func (p *fakeProxy) Targets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.targets...)
}

// Users returns the auth usernames presented, in order.
func (p *fakeProxy) Users() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.users...)
}

// AddrTypes returns the SOCKS5 ATYP bytes seen (3 = domain name).
func (p *fakeProxy) AddrTypes() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.atyp...)
}

func (p *fakeProxy) record(target, user string, atyp byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.targets = append(p.targets, target)
	if user != "" {
		p.users = append(p.users, user)
	}
	if atyp != 0 {
		p.atyp = append(p.atyp, atyp)
	}
}

// relay pipes bytes both ways until either side closes.
func relay(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(a, b); done <- struct{}{} }()
	go func() { _, _ = io.Copy(b, a); done <- struct{}{} }()
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}

// SOCKS5 is a fake SOCKS5 proxy.
type SOCKS5 struct{ *fakeProxy }

// NewSOCKS5 starts a fake SOCKS5 proxy. Non-empty username requires
// RFC 1929 username/password auth with exactly those credentials.
func NewSOCKS5(t *testing.T, username, password string) *SOCKS5 {
	return &SOCKS5{newFakeProxy(t, username, password, serveSOCKS5)}
}

func serveSOCKS5(p *fakeProxy, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 0x05 {
		return
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	user := ""
	if p.username != "" {
		if _, err := conn.Write([]byte{0x05, 0x02}); err != nil {
			return
		}
		authHead := make([]byte, 2)
		if _, err := io.ReadFull(conn, authHead); err != nil {
			return
		}
		userBytes := make([]byte, int(authHead[1]))
		if _, err := io.ReadFull(conn, userBytes); err != nil {
			return
		}
		passLen := make([]byte, 1)
		if _, err := io.ReadFull(conn, passLen); err != nil {
			return
		}
		passBytes := make([]byte, int(passLen[0]))
		if _, err := io.ReadFull(conn, passBytes); err != nil {
			return
		}
		user = string(userBytes)
		if user != p.username || string(passBytes) != p.password {
			_, _ = conn.Write([]byte{0x01, 0x01})
			p.record("", user, 0)
			return
		}
		if _, err := conn.Write([]byte{0x01, 0x00}); err != nil {
			return
		}
	} else if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
		return
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil || req[1] != 0x01 {
		return
	}
	var host string
	switch req[3] {
	case 0x01:
		ip := make([]byte, 4)
		if _, err := io.ReadFull(conn, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 0x03:
		lenByte := make([]byte, 1)
		if _, err := io.ReadFull(conn, lenByte); err != nil {
			return
		}
		name := make([]byte, int(lenByte[0]))
		if _, err := io.ReadFull(conn, name); err != nil {
			return
		}
		host = string(name)
	case 0x04:
		ip := make([]byte, 16)
		if _, err := io.ReadFull(conn, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	default:
		return
	}
	portBytes := make([]byte, 2)
	if _, err := io.ReadFull(conn, portBytes); err != nil {
		return
	}
	port := int(binary.BigEndian.Uint16(portBytes))
	target := net.JoinHostPort(host, strconv.Itoa(port))
	p.record(target, user, req[3])

	upstream, err := net.Dial("tcp", target)
	if err != nil {
		_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer func() { _ = upstream.Close() }()
	if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0}); err != nil {
		return
	}
	relay(conn, upstream)
}

// HTTPConnect is a fake HTTP CONNECT proxy.
type HTTPConnect struct{ *fakeProxy }

// NewHTTPConnect starts a fake CONNECT proxy. Non-empty username
// requires matching Basic Proxy-Authorization (407 otherwise).
func NewHTTPConnect(t *testing.T, username, password string) *HTTPConnect {
	return &HTTPConnect{newFakeProxy(t, username, password, serveHTTPConnect)}
}

func serveHTTPConnect(p *fakeProxy, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	fields := strings.Fields(line)
	if len(fields) < 2 || fields[0] != "CONNECT" {
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		return
	}
	target := fields[1]
	user := ""
	for {
		header, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		if header == "\r\n" || header == "\n" {
			break
		}
		if strings.HasPrefix(strings.ToLower(header), "proxy-authorization:") {
			value := strings.TrimSpace(header[len("proxy-authorization:"):])
			if encoded, ok := strings.CutPrefix(value, "Basic "); ok {
				if decoded, err := base64.StdEncoding.DecodeString(encoded); err == nil {
					u, pass, _ := strings.Cut(string(decoded), ":")
					user = u
					if p.username != "" && (u != p.username || pass != p.password) {
						user = u + " (bad password)"
					}
				}
			}
		}
	}
	if p.username != "" && user != p.username {
		p.record(target, user, 0)
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic\r\n\r\n")
		return
	}
	p.record(target, user, 0)
	upstream, err := net.Dial("tcp", target)
	if err != nil {
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer func() { _ = upstream.Close() }()
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if reader.Buffered() > 0 {
		relay(&bufferedReaderConn{Conn: conn, reader: reader}, upstream)
		return
	}
	relay(conn, upstream)
}

type bufferedReaderConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedReaderConn) Read(b []byte) (int, error) { return c.reader.Read(b) }
