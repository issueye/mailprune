package provider

import (
	"bytes"
	"net"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/learningdog1/mailprune/internal/mail"
)

// Some servers (NetEase 163/126 family, QQ) refuse mailbox access with
// "Unsafe Login" until the client sends an RFC 2971 ID command
// identifying itself. go-imap v2 beta cannot parse the list-form
// "* ID (...)" response those servers send (its decoder expects an
// atom where the list opens, and the parse error kills the session),
// so the ID response is rewritten to "* ID NIL" at the raw
// connection layer before the library sees it. The filter is only
// installed for servers that need the handshake, only until the ID
// command completes, and the pre-ID traffic it buffers is just the
// greeting/capability/login lines — no literals, no mail data.

// needsIDHandshake reports whether this account's server is known to
// demand an ID command before SELECT. Provider-private knowledge:
// preset kind, or a manual configuration pointing at those hosts.
func needsIDHandshake(settings mail.Settings) bool {
	switch settings.ProviderKind {
	case "163", "126", "qq":
		return true
	}
	host := strings.ToLower(strings.TrimSpace(settings.IMAPHost))
	for _, suffix := range []string{
		"163.com", "126.com", "yeah.net", "188.com", "netease.com",
		"qq.com", "foxmail.com",
	} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

// idFilterConn rewrites "* ID (...)" untagged responses to
// "* ID NIL" until finish is called.
type idFilterConn struct {
	net.Conn
	in  []byte // raw bytes not yet line-processed
	out []byte // processed bytes ready for the library
	// done is set by the dial goroutine while the library's reader
	// goroutine is in Read/process, hence atomic.
	done atomic.Bool
	err  error // sticky read error, delivered after out drains
}

func (c *idFilterConn) finish() { c.done.Store(true) }

func (c *idFilterConn) Read(p []byte) (int, error) {
	for len(c.out) == 0 {
		if c.done.Load() && len(c.in) == 0 {
			return c.Conn.Read(p)
		}
		if c.err != nil {
			if len(c.in) > 0 {
				c.out, c.in = c.in, nil
				break
			}
			return 0, c.err
		}
		buf := make([]byte, 4096)
		n, err := c.Conn.Read(buf)
		if n > 0 {
			c.in = append(c.in, buf[:n]...)
			c.process()
		}
		if err != nil {
			c.err = err
		}
	}
	n := copy(p, c.out)
	c.out = c.out[n:]
	return n, nil
}

// process moves complete lines from in to out, rewriting ID
// responses. An incomplete final line stays buffered.
func (c *idFilterConn) process() {
	for {
		if c.done.Load() {
			c.out = append(c.out, c.in...)
			c.in = nil
			return
		}
		idx := bytes.IndexByte(c.in, '\n')
		if idx < 0 {
			if len(c.in) > 64<<10 {
				// Not a greeting/login line; pass through rather
				// than buffer without bound.
				c.out = append(c.out, c.in...)
				c.in = nil
			}
			return
		}
		line := c.in[:idx+1]
		if isIDListResponse(line) {
			consumed, complete := consumeIDResponse(c.in)
			if !complete {
				return // wait for the rest of the response
			}
			c.out = append(c.out, []byte("* ID NIL\r\n")...)
			c.in = c.in[consumed:]
			continue
		}
		c.out = append(c.out, line...)
		c.in = c.in[idx+1:]
	}
}

func isIDListResponse(line []byte) bool {
	return bytes.HasPrefix(line, []byte("* ID ("))
}

// consumeIDResponse returns the length of one "* ID (...)" response
// including its CRLF, honoring quoted strings (parentheses inside
// quotes do not nest) and literal values ({n} followed by n bytes).
// complete is false when more bytes are needed.
func consumeIDResponse(in []byte) (consumed int, complete bool) {
	depth := 0
	i := len("* ID ")
	for i < len(in) {
		switch in[i] {
		case '"':
			i++
			for i < len(in) && in[i] != '"' {
				if in[i] == '\\' {
					i++
				}
				i++
			}
			if i >= len(in) {
				return 0, false
			}
			i++
		case '{':
			end := bytes.IndexByte(in[i:], '}')
			if end < 0 {
				return 0, false
			}
			size, err := strconv.Atoi(string(in[i+1 : i+end]))
			if err != nil {
				// Not a literal marker; treat as a plain byte.
				i++
				continue
			}
			// {n}\r\n + n literal bytes.
			start := i + end + 1
			if start+2 > len(in) {
				return 0, false
			}
			if in[start] == '\r' {
				start++
			}
			if start < len(in) && in[start] == '\n' {
				start++
			}
			if start+size > len(in) {
				return 0, false
			}
			i = start + size
		case '(':
			depth++
			i++
		case ')':
			depth--
			i++
			if depth == 0 {
				// Rest of the line up to and including CRLF.
				nl := bytes.IndexByte(in[i:], '\n')
				if nl < 0 {
					return 0, false
				}
				return i + nl + 1, true
			}
		default:
			i++
		}
	}
	return 0, false
}
