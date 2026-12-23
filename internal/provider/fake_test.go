package provider

// Hand-written fake IMAP/SMTP servers speaking the real wire protocols
// over real TLS, so connection tests and sync exercise the same code
// paths as production. The IMAP fake keeps an in-memory mailbox the
// tests can mutate between syncs (append, flag, expunge).

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testTLS returns a server TLS config with a self-signed cert for
// 127.0.0.1/localhost and a client config trusting it.
func testTLS(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	pool := x509.NewCertPool()
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{cert}},
		&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

type fakeMsg struct {
	uid   uint32
	flags []string
	raw   string
	date  time.Time
}

type fakeFolder struct {
	uidValidity uint32
	msgs        []fakeMsg
}

func (f *fakeFolder) uidNext() uint32 {
	next := uint32(1)
	for _, m := range f.msgs {
		if m.uid >= next {
			next = m.uid + 1
		}
	}
	return next
}

type fakeIMAP struct {
	addr     string
	user     string
	pass     string
	tlsCfg   *tls.Config
	startTLS bool

	mu      sync.Mutex
	folders map[string]*fakeFolder
	order   []string
	// idleCh receives a poke when a test appends mail during IDLE.
	idleCh chan struct{}
}

func newFakeIMAP(t *testing.T, startTLS bool) (*fakeIMAP, *tls.Config) {
	t.Helper()
	serverTLS, clientTLS := testTLS(t)
	f := &fakeIMAP{
		user: "user@example.com", pass: "auth-code-1234",
		tlsCfg: serverTLS, startTLS: startTLS,
		folders: map[string]*fakeFolder{}, idleCh: make(chan struct{}, 16),
	}
	f.addFolder("INBOX", 1001)
	f.addFolder("Sent", 1002)
	f.addFolder("Drafts", 1003)
	f.addFolder("Trash", 1004)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if !startTLS {
		ln = tls.NewListener(ln, serverTLS)
	}
	f.addr = ln.Addr().String()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f, clientTLS
}

func (f *fakeIMAP) addFolder(name string, uidValidity uint32) {
	f.folders[name] = &fakeFolder{uidValidity: uidValidity}
	f.order = append(f.order, name)
}

// append adds a message with the next UID and pokes any IDLE session.
func (f *fakeIMAP) append(folder, raw string, flags ...string) uint32 {
	f.mu.Lock()
	fld := f.folders[folder]
	uid := fld.uidNext()
	fld.msgs = append(fld.msgs, fakeMsg{uid: uid, flags: flags, raw: raw, date: time.Now()})
	f.mu.Unlock()
	select {
	case f.idleCh <- struct{}{}:
	default:
	}
	return uid
}

func (f *fakeIMAP) expunge(folder string, uid uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fld := f.folders[folder]
	kept := fld.msgs[:0]
	for _, m := range fld.msgs {
		if m.uid != uid {
			kept = append(kept, m)
		}
	}
	fld.msgs = kept
}

func (f *fakeIMAP) setFlags(folder string, uid uint32, flags ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.folders[folder].msgs {
		if f.folders[folder].msgs[i].uid == uid {
			f.folders[folder].msgs[i].flags = flags
		}
	}
}

func (f *fakeIMAP) hostPort() (string, int) {
	host, port, _ := net.SplitHostPort(f.addr)
	p, _ := strconv.Atoi(port)
	return host, p
}

var specialAttrs = map[string]string{
	"Sent": `\Sent`, "Drafts": `\Drafts`, "Trash": `\Trash`, "Junk": `\Junk`,
}

func (f *fakeIMAP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	send := func(format string, args ...any) {
		_, _ = fmt.Fprintf(w, format+"\r\n", args...)
		_ = w.Flush()
	}
	send("* OK [CAPABILITY IMAP4rev1 IDLE UIDPLUS ID] fake ready")
	selected := ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		parts := strings.SplitN(line, " ", 3)
		if len(parts) < 2 {
			continue
		}
		tag, verb := parts[0], strings.ToUpper(parts[1])
		rest := ""
		if len(parts) == 3 {
			rest = parts[2]
		}
		switch verb {
		case "CAPABILITY":
			caps := "IMAP4rev1 IDLE UIDPLUS ID"
			if f.startTLS {
				caps += " STARTTLS LOGINDISABLED"
			}
			send("* CAPABILITY %s", caps)
			send("%s OK capability done", tag)
		case "STARTTLS":
			send("%s OK begin TLS", tag)
			tlsConn := tls.Server(conn, f.tlsCfg)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			r = bufio.NewReader(conn)
			w = bufio.NewWriter(conn)
		case "LOGIN":
			user, pass := parseLogin(rest)
			if user == f.user && pass == f.pass {
				send("%s OK login done", tag)
			} else {
				send("%s NO [AUTHENTICATIONFAILED] bad credentials", tag)
			}
		case "ID":
			send(`* ID ("name" "fake" "version" "1.0")`)
			send("%s OK id done", tag)
		case "LIST":
			f.mu.Lock()
			for _, name := range f.order {
				attrs := `\HasNoChildren`
				if attr, ok := specialAttrs[name]; ok {
					attrs += " " + attr
				}
				send(`* LIST (%s) "/" %s`, attrs, quoteIMAP(name))
			}
			f.mu.Unlock()
			send("%s OK list done", tag)
		case "SELECT", "EXAMINE":
			name := unquoteIMAP(strings.TrimSpace(rest))
			f.mu.Lock()
			fld := f.folders[name]
			f.mu.Unlock()
			if fld == nil {
				send("%s NO no such mailbox", tag)
				continue
			}
			selected = name
			f.mu.Lock()
			n, next, validity := len(fld.msgs), fld.uidNext(), fld.uidValidity
			f.mu.Unlock()
			send(`* FLAGS (\Answered \Flagged \Deleted \Seen \Draft)`)
			send(`* OK [PERMANENTFLAGS (\Answered \Flagged \Deleted \Seen \Draft \*)] flags`)
			send("* %d EXISTS", n)
			send("* 0 RECENT")
			send("* OK [UIDVALIDITY %d] validity", validity)
			send("* OK [UIDNEXT %d] next", next)
			send("%s OK [READ-WRITE] select done", tag)
		case "UID":
			sub := strings.SplitN(rest, " ", 2)
			switch strings.ToUpper(sub[0]) {
			case "SEARCH":
				f.mu.Lock()
				var uids []string
				for _, m := range f.folders[selected].msgs {
					uids = append(uids, strconv.Itoa(int(m.uid)))
				}
				f.mu.Unlock()
				send("* SEARCH %s", strings.Join(uids, " "))
				send("%s OK search done", tag)
			case "FETCH":
				f.serveFetch(send, w, selected, sub[1])
				send("%s OK fetch done", tag)
			default:
				send("%s BAD unknown uid command", tag)
			}
		case "FETCH":
			f.serveFetch(send, w, selected, rest)
			send("%s OK fetch done", tag)
		case "IDLE":
			send("+ idling")
			done := make(chan string, 1)
			go func() {
				line, _ := r.ReadString('\n')
				done <- strings.TrimSpace(line)
			}()
			idling := true
			for idling {
				select {
				case <-f.idleCh:
					f.mu.Lock()
					n := len(f.folders[selected].msgs)
					f.mu.Unlock()
					send("* %d EXISTS", n)
				case <-done:
					idling = false
				}
			}
			send("%s OK idle done", tag)
		case "NOOP":
			send("%s OK noop done", tag)
		case "CLOSE", "UNSELECT":
			selected = ""
			send("%s OK close done", tag)
		case "LOGOUT":
			send("* BYE bye")
			send("%s OK logout done", tag)
			return
		default:
			send("%s BAD unknown command", tag)
		}
	}
}

// serveFetch answers "UID FETCH <set> (<items>)" (rest = "<set> (<items>)").
// Supported items: UID, FLAGS, ENVELOPE, INTERNALDATE, RFC822.SIZE,
// BODYSTRUCTURE, BODY[]/BODY.PEEK[] and BODY[part]/BODY.PEEK[part].
func (f *fakeIMAP) serveFetch(send func(string, ...any), w *bufio.Writer, folder, rest string) {
	setPart, items := rest, ""
	if i := strings.Index(rest, " "); i >= 0 {
		setPart, items = rest[:i], strings.ToUpper(rest[i+1:])
	}
	want := parseUIDSet(setPart)
	f.mu.Lock()
	msgs := append([]fakeMsg(nil), f.folders[folder].msgs...)
	f.mu.Unlock()
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].uid < msgs[j].uid })
	// Body section request, if any: BODY[] / BODY.PEEK[] / BODY.PEEK[2]...
	section, hasSection := "", false
	if i := strings.Index(items, "BODY"); i >= 0 {
		rest2 := items[i:]
		if j := strings.Index(rest2, "]"); j >= 0 {
			section, hasSection = rest2[:j+1], true
		}
	}
	for i, m := range msgs {
		if want != nil && !want[m.uid] {
			continue
		}
		fields := []string{fmt.Sprintf("UID %d", m.uid)}
		if strings.Contains(items, "FLAGS") {
			fields = append(fields, fmt.Sprintf("FLAGS (%s)", strings.Join(m.flags, " ")))
		}
		if strings.Contains(items, "ENVELOPE") {
			fields = append(fields, "ENVELOPE "+envelopeOf(m.raw))
		}
		if strings.Contains(items, "INTERNALDATE") {
			fields = append(fields, fmt.Sprintf("INTERNALDATE %q", m.date.Format("02-Jan-2006 15:04:05 -0700")))
		}
		if strings.Contains(items, "RFC822.SIZE") {
			fields = append(fields, fmt.Sprintf("RFC822.SIZE %d", len(m.raw)))
		}
		if strings.Contains(items, "BODYSTRUCTURE") {
			fields = append(fields, "BODYSTRUCTURE "+bodyStructureOf(m.raw))
		}
		if hasSection {
			// Literal must be the last field for the client's parser.
			payload := sectionPayload(m.raw, section)
			// Responses name the section BODY[...]; PEEK is request-only.
			label := strings.Replace(section, "BODY.PEEK", "BODY", 1)
			_, _ = fmt.Fprintf(w, "* %d FETCH (%s %s {%d}\r\n%s)\r\n",
				i+1, strings.Join(fields, " "), label, len(payload), payload)
			_ = w.Flush()
			continue
		}
		send("* %d FETCH (%s)", i+1, strings.Join(fields, " "))
	}
}

// sectionPayload returns the literal for a BODY[...] section: the whole
// message for [], the raw (still transfer-encoded) part body for [n.m].
func sectionPayload(raw, section string) string {
	open := strings.Index(section, "[")
	inner := strings.TrimSuffix(section[open+1:], "]")
	if inner == "" {
		return raw
	}
	var path []int
	for _, seg := range strings.Split(inner, ".") {
		n, err := strconv.Atoi(seg)
		if err != nil {
			return ""
		}
		path = append(path, n)
	}
	entity := parseEntity(raw)
	for depth, n := range path {
		if entity == nil {
			return ""
		}
		if len(entity.children) > 0 {
			if n < 1 || n > len(entity.children) {
				return ""
			}
			entity = entity.children[n-1]
			continue
		}
		// Single-part message: part 1 is the body itself.
		if depth == 0 && n == 1 && len(path) == 1 {
			return entity.body
		}
		return ""
	}
	if entity == nil {
		return ""
	}
	return entity.body
}

// mimeEntity is one parsed MIME node of a fake message.
type mimeEntity struct {
	header   mail.Header
	body     string // raw, still transfer-encoded
	children []*mimeEntity
}

func parseEntity(raw string) *mimeEntity {
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		return &mimeEntity{header: mail.Header{}, body: raw}
	}
	body, _ := readAllString(msg.Body)
	entity := &mimeEntity{header: msg.Header, body: body}
	mediaType, params, _ := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if strings.HasPrefix(mediaType, "multipart/") && params["boundary"] != "" {
		reader := multipart.NewReader(strings.NewReader(body), params["boundary"])
		for {
			part, err := reader.NextPart()
			if err != nil {
				break
			}
			partBody, _ := readAllString(part)
			child := &mimeEntity{header: mail.Header(part.Header),
				body: strings.TrimSuffix(partBody, "\r\n")}
			childType, childParams, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
			if strings.HasPrefix(childType, "multipart/") && childParams["boundary"] != "" {
				sub := parseEntity("Content-Type: " + part.Header.Get("Content-Type") +
					"\r\n\r\n" + partBody)
				child.children = sub.children
			}
			entity.children = append(entity.children, child)
		}
	}
	return entity
}

func readAllString(r interface{ Read([]byte) (int, error) }) (string, error) {
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String(), nil
		}
	}
}

// bodyStructureOf renders an extended BODYSTRUCTURE for a raw message.
func bodyStructureOf(raw string) string {
	return structureOf(parseEntity(raw))
}

func structureOf(e *mimeEntity) string {
	mediaType, params, _ := mime.ParseMediaType(e.header.Get("Content-Type"))
	if mediaType == "" {
		mediaType = "text/plain"
	}
	typ, subtype, _ := strings.Cut(mediaType, "/")
	if len(e.children) > 0 {
		var parts []string
		for _, child := range e.children {
			parts = append(parts, structureOf(child))
		}
		return "(" + strings.Join(parts, " ") + " " + quoteIMAP(subtype) +
			` ("boundary" ` + quoteIMAP(params["boundary"]) + ") NIL NIL)"
	}
	paramList := "NIL"
	if len(params) > 0 {
		var pairs []string
		keys := make([]string, 0, len(params))
		for k := range params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			pairs = append(pairs, quoteIMAP(k)+" "+quoteIMAP(params[k]))
		}
		paramList = "(" + strings.Join(pairs, " ") + ")"
	}
	id := "NIL"
	if cid := e.header.Get("Content-Id"); cid != "" {
		id = quoteIMAP(cid)
	}
	encoding := e.header.Get("Content-Transfer-Encoding")
	if encoding == "" {
		encoding = "7bit"
	}
	disposition := "NIL"
	if disp := e.header.Get("Content-Disposition"); disp != "" {
		dispType, dispParams, _ := mime.ParseMediaType(disp)
		if filename := dispParams["filename"]; filename != "" {
			disposition = "(" + quoteIMAP(dispType) + ` ("filename" ` +
				quoteIMAP(filename) + "))"
		} else {
			disposition = "(" + quoteIMAP(dispType) + " NIL)"
		}
	}
	base := fmt.Sprintf("(%s %s %s %s NIL %s %d",
		quoteIMAP(typ), quoteIMAP(subtype), paramList, id,
		quoteIMAP(encoding), len(e.body))
	if typ == "text" {
		lines := strings.Count(e.body, "\n")
		return base + fmt.Sprintf(" %d NIL %s NIL NIL)", lines, disposition)
	}
	return base + " NIL " + disposition + " NIL NIL)"
}

func parseUIDSet(s string) map[uint32]bool {
	if s == "1:*" || s == "*" {
		return nil
	}
	out := map[uint32]bool{}
	for _, part := range strings.Split(s, ",") {
		if lo, hi, ok := strings.Cut(part, ":"); ok {
			a, _ := strconv.Atoi(lo)
			b, _ := strconv.Atoi(hi)
			if hi == "*" {
				return nil // open range: everything (tests stay small)
			}
			for u := a; u <= b; u++ {
				out[uint32(u)] = true
			}
			continue
		}
		if n, err := strconv.Atoi(part); err == nil {
			out[uint32(n)] = true
		}
	}
	return out
}

func parseLogin(rest string) (string, string) {
	fields := splitQuoted(rest)
	if len(fields) >= 2 {
		return fields[0], fields[1]
	}
	return "", ""
}

func splitQuoted(s string) []string {
	var out []string
	for len(s) > 0 {
		s = strings.TrimSpace(s)
		if s == "" {
			break
		}
		if s[0] == '"' {
			end := 1
			var b strings.Builder
			for end < len(s) && s[end] != '"' {
				if s[end] == '\\' && end+1 < len(s) {
					end++
				}
				b.WriteByte(s[end])
				end++
			}
			out = append(out, b.String())
			s = s[end+1:]
			continue
		}
		if i := strings.IndexByte(s, ' '); i >= 0 {
			out = append(out, s[:i])
			s = s[i+1:]
		} else {
			out = append(out, s)
			break
		}
	}
	return out
}

func quoteIMAP(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func unquoteIMAP(s string) string {
	if fields := splitQuoted(s); len(fields) > 0 {
		return fields[0]
	}
	return s
}

// envelopeOf builds an IMAP ENVELOPE from a raw message's headers.
func envelopeOf(raw string) string {
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		return `(NIL "" NIL NIL NIL NIL NIL NIL NIL NIL)`
	}
	h := msg.Header
	dec := &mime.WordDecoder{}
	decode := func(s string) string {
		if out, err := dec.DecodeHeader(s); err == nil {
			return out
		}
		return s
	}
	addrList := func(key string) string {
		addrs, err := h.AddressList(key)
		if err != nil || len(addrs) == 0 {
			return "NIL"
		}
		var parts []string
		for _, a := range addrs {
			mailbox, host, _ := strings.Cut(a.Address, "@")
			name := "NIL"
			if a.Name != "" {
				name = quoteIMAP(decode(a.Name))
			}
			parts = append(parts, fmt.Sprintf("(%s NIL %s %s)", name, quoteIMAP(mailbox), quoteIMAP(host)))
		}
		return "(" + strings.Join(parts, " ") + ")"
	}
	date := "NIL"
	if d, err := h.Date(); err == nil {
		date = quoteIMAP(d.Format(time.RFC1123Z))
	}
	msgID := "NIL"
	if id := strings.TrimSpace(h.Get("Message-Id")); id != "" {
		msgID = quoteIMAP(id)
	}
	return fmt.Sprintf("(%s %s %s %s %s %s NIL NIL NIL %s)",
		date, quoteIMAP(decode(h.Get("Subject"))),
		addrList("From"), addrList("From"), addrList("Reply-To"), addrList("To"), msgID)
}

// ---- fake SMTP ----

type fakeSMTP struct {
	addr     string
	user     string
	pass     string
	mechs    string // AUTH advertisement, e.g. "LOGIN" or "PLAIN LOGIN"
	startTLS bool
	tlsCfg   *tls.Config

	mu       sync.Mutex
	authUsed string
}

func newFakeSMTP(t *testing.T, startTLS bool, mechs string) (*fakeSMTP, *tls.Config) {
	t.Helper()
	serverTLS, clientTLS := testTLS(t)
	f := &fakeSMTP{user: "user@example.com", pass: "auth-code-1234",
		mechs: mechs, startTLS: startTLS, tlsCfg: serverTLS}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if !startTLS {
		ln = tls.NewListener(ln, serverTLS)
	}
	f.addr = ln.Addr().String()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f, clientTLS
}

func (f *fakeSMTP) hostPort() (string, int) {
	host, port, _ := net.SplitHostPort(f.addr)
	p, _ := strconv.Atoi(port)
	return host, p
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	send := func(format string, args ...any) {
		_, _ = fmt.Fprintf(w, format+"\r\n", args...)
		_ = w.Flush()
	}
	send("220 fake ESMTP ready")
	tlsDone := !f.startTLS
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		verb, rest, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		switch strings.ToUpper(verb) {
		case "EHLO", "HELO":
			send("250-fake greets")
			if f.startTLS && !tlsDone {
				send("250-STARTTLS")
			}
			if tlsDone {
				send("250-AUTH %s", f.mechs)
			}
			send("250 OK")
		case "STARTTLS":
			send("220 ready to start TLS")
			tlsConn := tls.Server(conn, f.tlsCfg)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			r = bufio.NewReader(conn)
			w = bufio.NewWriter(conn)
			tlsDone = true
		case "AUTH":
			mech, initial, _ := strings.Cut(rest, " ")
			mech = strings.ToUpper(mech)
			f.mu.Lock()
			f.authUsed = mech
			f.mu.Unlock()
			ok := false
			switch mech {
			case "PLAIN":
				raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(initial))
				parts := strings.Split(string(raw), "\x00")
				ok = len(parts) == 3 && parts[1] == f.user && parts[2] == f.pass
			case "LOGIN":
				// go-sasl sends the username as initial response; the
				// classic two-challenge flow has none. Support both.
				user := []byte(nil)
				if strings.TrimSpace(initial) != "" {
					user, _ = base64.StdEncoding.DecodeString(strings.TrimSpace(initial))
				} else {
					send("334 VXNlcm5hbWU6")
					userLine, _ := r.ReadString('\n')
					user, _ = base64.StdEncoding.DecodeString(strings.TrimSpace(userLine))
				}
				send("334 UGFzc3dvcmQ6")
				passLine, _ := r.ReadString('\n')
				pass, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(passLine))
				ok = string(user) == f.user && string(pass) == f.pass
			}
			if ok {
				send("235 authentication successful")
			} else {
				send("535 authentication failed")
			}
		case "QUIT":
			send("221 bye")
			return
		case "NOOP", "RSET":
			send("250 OK")
		default:
			send("502 command not implemented")
		}
	}
}
