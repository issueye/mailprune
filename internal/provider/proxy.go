package provider

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
)

// Network proxy support (P17): SOCKS5 and HTTP CONNECT tunnels for
// every outbound connection — IMAP, SMTP, OAuth token requests and
// connection tests share dialThroughProxy. The target hostname is
// handed to the proxy unresolved (SOCKS5 domain address, CONNECT
// authority), so DNS happens at the proxy, never locally. A proxy
// failure is a connection failure with the reason spelled out; it
// never falls back to a direct dial, which would leak the real IP
// and silently override the user's routing intent. TLS still runs
// end to end over the tunnel with full certificate verification.

// proxyAddr renders the proxy endpoint for errors (never credentials).
func proxyAddr(p mail.Proxy) string {
	return net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
}

// dialThroughProxy opens a TCP connection to host:port through the
// proxy. host is passed to the proxy as-is for remote resolution.
func dialThroughProxy(ctx context.Context, p mail.Proxy, host string, port int) (net.Conn, error) {
	dialer := &net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddr(p))
	if err != nil {
		return nil, fmt.Errorf("代理 %s 连接失败: %w", proxyAddr(p), err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	// Cancellation must interrupt a blocked handshake read.
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stop:
		}
	}()
	defer close(stop)

	var tunnel net.Conn
	switch p.Kind {
	case mail.ProxySOCKS5:
		err = socks5Connect(conn, p, host, port)
		tunnel = conn
	case mail.ProxyHTTP:
		tunnel, err = httpConnect(conn, p, host, port)
	default:
		err = fmt.Errorf("未知代理类型 %q", p.Kind)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = tunnel.SetDeadline(time.Time{})
	return tunnel, nil
}

// socks5Connect runs the SOCKS5 greeting, optional username/password
// auth (RFC 1929) and CONNECT with a domain address so the proxy
// resolves the target hostname.
func socks5Connect(conn net.Conn, p mail.Proxy, host string, port int) error {
	methods := []byte{0x00}
	if p.Username != "" {
		methods = []byte{0x00, 0x02}
	}
	greeting := append([]byte{0x05, byte(len(methods))}, methods...)
	if _, err := conn.Write(greeting); err != nil {
		return fmt.Errorf("代理 %s 握手失败: %w", proxyAddr(p), err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return fmt.Errorf("代理 %s 握手失败: %w", proxyAddr(p), err)
	}
	if reply[0] != 0x05 {
		return fmt.Errorf("代理 %s 不是 SOCKS5 服务（版本 %d）", proxyAddr(p), reply[0])
	}
	switch reply[1] {
	case 0x00:
	case 0x02:
		if p.Username == "" {
			return fmt.Errorf("代理 %s 要求用户名/密码认证，请在代理设置中填写", proxyAddr(p))
		}
		if err := socks5Auth(conn, p); err != nil {
			return err
		}
	case 0xFF:
		return fmt.Errorf("代理 %s 拒绝了认证方式（无可接受的方法）", proxyAddr(p))
	default:
		return fmt.Errorf("代理 %s 要求不支持的认证方式 %d", proxyAddr(p), reply[1])
	}

	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return fmt.Errorf("目标主机名过长: %q", host)
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], uint16(port))
	req = append(req, portBytes[:]...)
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("代理 %s 隧道请求失败: %w", proxyAddr(p), err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return fmt.Errorf("代理 %s 隧道请求失败: %w", proxyAddr(p), err)
	}
	if head[0] != 0x05 {
		return fmt.Errorf("代理 %s 响应异常（版本 %d）", proxyAddr(p), head[0])
	}
	if head[1] != 0x00 {
		return fmt.Errorf("代理 %s 无法连接 %s:%d：%s", proxyAddr(p), host, port,
			socks5ReplyText(head[1]))
	}
	// Skip the bound address.
	var skip int
	switch head[3] {
	case 0x01:
		skip = 4
	case 0x04:
		skip = 16
	case 0x03:
		lenByte := make([]byte, 1)
		if _, err := io.ReadFull(conn, lenByte); err != nil {
			return fmt.Errorf("代理 %s 响应不完整: %w", proxyAddr(p), err)
		}
		skip = int(lenByte[0])
	default:
		return fmt.Errorf("代理 %s 响应地址类型异常 %d", proxyAddr(p), head[3])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(skip+2)); err != nil {
		return fmt.Errorf("代理 %s 响应不完整: %w", proxyAddr(p), err)
	}
	return nil
}

func socks5Auth(conn net.Conn, p mail.Proxy) error {
	if len(p.Username) > 255 || len(p.Password) > 255 {
		return fmt.Errorf("代理用户名/密码过长（SOCKS5 上限 255 字节）")
	}
	req := []byte{0x01, byte(len(p.Username))}
	req = append(req, p.Username...)
	req = append(req, byte(len(p.Password)))
	req = append(req, p.Password...)
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("代理 %s 认证失败: %w", proxyAddr(p), err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return fmt.Errorf("代理 %s 认证失败: %w", proxyAddr(p), err)
	}
	if reply[1] != 0x00 {
		return fmt.Errorf("代理 %s 认证被拒：用户名或密码不正确", proxyAddr(p))
	}
	return nil
}

func socks5ReplyText(code byte) string {
	switch code {
	case 0x01:
		return "代理内部错误"
	case 0x02:
		return "代理规则不允许连接该目标"
	case 0x03:
		return "网络不可达"
	case 0x04:
		return "主机不可达（域名可能无法解析）"
	case 0x05:
		return "目标拒绝连接"
	case 0x06:
		return "TTL 过期"
	case 0x07:
		return "代理不支持 CONNECT 命令"
	case 0x08:
		return "代理不支持该地址类型"
	}
	return fmt.Sprintf("SOCKS5 错误码 %d", code)
}

// httpConnect issues an HTTP CONNECT with the target authority
// (hostname unresolved) and optional Basic proxy credentials.
func httpConnect(conn net.Conn, p mail.Proxy, host string, port int) (net.Conn, error) {
	authority := net.JoinHostPort(host, strconv.Itoa(port))
	var b strings.Builder
	fmt.Fprintf(&b, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", authority, authority)
	if p.Username != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(p.Username + ":" + p.Password))
		fmt.Fprintf(&b, "Proxy-Authorization: Basic %s\r\n", cred)
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(conn, b.String()); err != nil {
		return nil, fmt.Errorf("代理 %s 隧道请求失败: %w", proxyAddr(p), err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, fmt.Errorf("代理 %s 响应无法解析: %w", proxyAddr(p), err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		hint := ""
		if resp.StatusCode == http.StatusProxyAuthRequired {
			hint = "（代理要求认证，请检查用户名/密码）"
		}
		return nil, fmt.Errorf("代理 %s 无法连接 %s：HTTP %d %s%s",
			proxyAddr(p), authority, resp.StatusCode,
			strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode))), hint)
	}
	if reader.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: reader}, nil
	}
	return conn, nil
}

// bufferedConn drains bytes the CONNECT response reader buffered
// past the header block before reading from the socket.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.reader.Read(b) }

// TestProxy verifies a proxy end to end: tunnel to the target IMAP
// port, TLS handshake with certificate verification for implicit
// TLS, then read the server greeting line. It returns the greeting
// (trimmed, capped) as proof. Any failure names the proxy step that
// failed; there is no direct-dial fallback.
func (g *Generic) TestProxy(ctx context.Context, p mail.Proxy, host string, port int, security mail.Security) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout())
	defer cancel()
	conn, err := dialThroughProxy(ctx, p, host, port)
	if err != nil {
		return "", fmt.Errorf("代理测试失败（%w）: %v", ErrConnection, err)
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if security != mail.SecurityStartTLS {
		tlsConn := tls.Client(conn, g.tlsConfig(host))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return "", fmt.Errorf("代理隧道已通，但目标 TLS 握手失败（%w）: %v", ErrConnection, err)
		}
		conn = tlsConn
		if deadline, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(deadline)
		}
	}
	line, err := bufio.NewReader(io.LimitReader(conn, 1024)).ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("代理隧道已通，但未读到服务器问候（%w）: %v", ErrConnection, err)
	}
	return strings.TrimSpace(line), nil
}
