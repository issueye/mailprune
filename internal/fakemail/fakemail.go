// Package fakemail is hand-written fake IMAP/SMTP servers speaking the
// real wire protocols over real TLS, shared by provider and mailbox
// integration tests. Test-only: nothing in the shipped binary imports it.
package fakemail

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
	"io"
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

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/simplifiedchinese"
)

var (
	sharedTLSOnce   sync.Once
	sharedTLSServer *tls.Config
	sharedTLSClient *tls.Config
	sharedTLSErr    error
)

// TestTLS returns a server TLS config with a self-signed cert for
// 127.0.0.1/localhost and a client config trusting it. The cert is
// shared process-wide so one client config trusts every fake (IMAP and
// SMTP together, as production roots would).
func TestTLS(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	sharedTLSOnce.Do(func() {
		sharedTLSServer, sharedTLSClient, sharedTLSErr = makeTestTLS()
	})
	if sharedTLSErr != nil {
		t.Fatal(sharedTLSErr)
	}
	return sharedTLSServer, sharedTLSClient
}

func makeTestTLS() (server, client *tls.Config, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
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
		return nil, nil, err
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	pool := x509.NewCertPool()
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	pool.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{cert}},
		&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

type Msg struct {
	UID   uint32
	Flags []string
	Raw   string
	Date  time.Time
}

type Folder struct {
	uidValidity uint32
	msgs        []Msg
	// attrs are explicit LIST attributes (e.g. `\All`); empty means
	// derive from the well-known name table.
	attrs []string
}

func (f *Folder) uidNext() uint32 {
	next := uint32(1)
	for _, m := range f.msgs {
		if m.UID >= next {
			next = m.UID + 1
		}
	}
	return next
}

type IMAP struct {
	addr string
	User string
	Pass string
	// OAuthToken, when set, is the only XOAUTH2 bearer token accepted
	// (for User). Empty rejects XOAUTH2.
	OAuthToken string
	// AuthUsed records the last auth mechanism ("LOGIN"/"XOAUTH2").
	AuthUsed string
	// Capability/failure switches, set via the Set* methods (safe
	// while sessions are live): noMove drops MOVE so clients exercise
	// the COPY fallback; noIdle drops IDLE (polling tests);
	// noUIDPlus drops UIDPLUS (UID EXPUNGE refused, bare EXPUNGE must
	// not be used); failCopy makes COPY fail with NO without touching
	// either folder (MOVE unaffected).
	noMove    bool
	noIdle    bool
	noUIDPlus bool
	failCopy  bool
	// failExpunge makes UID EXPUNGE fail with NO (messages stay,
	// marked \Deleted): the COPY-succeeded-then-expunge-failed
	// move retry path.
	failExpunge bool
	// requireID makes SELECT fail with "Unsafe Login" until the
	// session sends an ID command (NetEase-style).
	requireID bool
	// greetingDelay delays the greeting and silently discards
	// whatever the client sends meanwhile (QQ-style: commands
	// raced ahead of the greeting vanish without a response).
	greetingDelay time.Duration
	// dropAfterLoginNo closes the connection right after a LOGIN
	// NO, as some servers do; the client must still surface the
	// NO text rather than a bare EOF.
	dropAfterLoginNo bool
	// failSelect names folders whose SELECT fails (per-folder
	// sync failure injection).
	failSelect map[string]bool
	tlsCfg     *tls.Config
	startTLS   bool

	// LoginCount / IDCount / LastListReturnSpecialUse record wire
	// behavior for assertions (batch fetch = one login, ID
	// handshake sent, SPECIAL-USE requested). Guarded by mu; read
	// via the accessor methods.
	loginCount               int
	idCount                  int
	lastListReturnSpecialUse bool

	mu      sync.Mutex
	folders map[string]*Folder
	order   []string
	// idleCh receives a poke when a test appends mail during IDLE.
	idleCh chan struct{}
}

func NewIMAP(t *testing.T, startTLS bool) (*IMAP, *tls.Config) {
	t.Helper()
	serverTLS, clientTLS := TestTLS(t)
	f := &IMAP{
		User: "user@example.com", Pass: "auth-code-1234",
		tlsCfg: serverTLS, startTLS: startTLS,
		folders: map[string]*Folder{}, idleCh: make(chan struct{}, 16),
		failSelect: map[string]bool{},
	}
	f.addFolder("INBOX", 1001)
	f.addFolder("Sent", 1002)
	f.addFolder("Drafts", 1003)
	f.addFolder("Trash", 1004)
	f.addFolder("Archive", 1005)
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

func (f *IMAP) addFolder(name string, uidValidity uint32) {
	f.folders[name] = &Folder{uidValidity: uidValidity}
	f.order = append(f.order, name)
}

// append adds a message with the next UID and pokes any IDLE session.
func (f *IMAP) Append(folder, raw string, flags ...string) uint32 {
	f.mu.Lock()
	fld := f.folders[folder]
	if fld == nil {
		f.mu.Unlock()
		return 0
	}
	uid := fld.uidNext()
	fld.msgs = append(fld.msgs, Msg{UID: uid, Flags: flags, Raw: raw, Date: time.Now()})
	f.mu.Unlock()
	select {
	case f.idleCh <- struct{}{}:
	default:
	}
	return uid
}

func (f *IMAP) Expunge(folder string, uid uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fld := f.folders[folder]
	kept := fld.msgs[:0]
	for _, m := range fld.msgs {
		if m.UID != uid {
			kept = append(kept, m)
		}
	}
	fld.msgs = kept
}

func (f *IMAP) SetFlags(folder string, uid uint32, flags ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.folders[folder].msgs {
		if f.folders[folder].msgs[i].UID == uid {
			f.folders[folder].msgs[i].Flags = flags
		}
	}
}

// RenameFolder renames a folder server-side, keeping its messages and
// UIDValidity (as a real RENAME does).
func (f *IMAP) RenameFolder(oldName, newName string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fld := f.folders[oldName]
	if fld == nil {
		return
	}
	delete(f.folders, oldName)
	f.folders[newName] = fld
	for i, name := range f.order {
		if name == oldName {
			f.order[i] = newName
		}
	}
}

// ResetFolder replaces a folder's contents and UIDValidity, as if the
// folder was deleted and recreated: UIDs restart at 1, so the same UID
// now names a different message.
func (f *IMAP) ResetFolder(name string, uidValidity uint32, raws ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fld := &Folder{uidValidity: uidValidity}
	for _, raw := range raws {
		fld.msgs = append(fld.msgs, Msg{UID: fld.uidNext(), Raw: raw, Date: time.Now()})
	}
	if f.folders[name] == nil {
		f.order = append(f.order, name)
	}
	f.folders[name] = fld
}

func (f *IMAP) HostPort() (string, int) {
	host, port, _ := net.SplitHostPort(f.addr)
	p, _ := strconv.Atoi(port)
	return host, p
}

// SetNoMove drops/restores the MOVE capability.
func (f *IMAP) SetNoMove(v bool) { f.mu.Lock(); f.noMove = v; f.mu.Unlock() }

// SetNoIdle drops/restores the IDLE capability.
func (f *IMAP) SetNoIdle(v bool) { f.mu.Lock(); f.noIdle = v; f.mu.Unlock() }

// SetNoUIDPlus drops/restores the UIDPLUS capability.
func (f *IMAP) SetNoUIDPlus(v bool) {
	f.mu.Lock()
	f.noUIDPlus = v
	f.mu.Unlock()
}

// SetFailExpunge toggles UID EXPUNGE failure injection.
func (f *IMAP) SetFailExpunge(v bool) { f.mu.Lock(); f.failExpunge = v; f.mu.Unlock() }

// SetFailCopy toggles COPY failure injection.
func (f *IMAP) SetFailCopy(v bool) { f.mu.Lock(); f.failCopy = v; f.mu.Unlock() }

func (f *IMAP) switchValue(get func(*IMAP) bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return get(f)
}

var specialAttrs = map[string]string{
	"Sent": `\Sent`, "Drafts": `\Drafts`, "Trash": `\Trash`, "Junk": `\Junk`,
	"Archive": `\Archive`,
}

// caps renders the capability list for the connection state. Before
// STARTTLS a starttls server advertises STARTTLS + LOGINDISABLED (and
// no AUTH), like a real server; after the upgrade both disappear.
func (f *IMAP) caps(tlsDone bool) string {
	f.mu.Lock()
	noIdle, noUIDPlus, noMove := f.noIdle, f.noUIDPlus, f.noMove
	f.mu.Unlock()
	caps := []string{"IMAP4rev1"}
	if !noIdle {
		caps = append(caps, "IDLE")
	}
	if !noUIDPlus {
		caps = append(caps, "UIDPLUS")
	}
	if !noMove {
		caps = append(caps, "MOVE")
	}
	caps = append(caps, "ID", "SPECIAL-USE", "LIST-EXTENDED")
	if f.startTLS && !tlsDone {
		caps = append(caps, "STARTTLS", "LOGINDISABLED")
	} else {
		caps = append(caps, "AUTH=XOAUTH2")
	}
	return strings.Join(caps, " ")
}

func (f *IMAP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	send := func(format string, args ...any) {
		_, _ = fmt.Fprintf(w, format+"\r\n", args...)
		_ = w.Flush()
	}
	tlsDone := !f.startTLS
	authed := false
	idSeen := false
	f.mu.Lock()
	greetingDelay := f.greetingDelay
	f.mu.Unlock()
	if greetingDelay > 0 {
		// Discard whatever arrives before the greeting, like QQ:
		// a raced LOGIN is never answered.
		_ = conn.SetReadDeadline(time.Now().Add(greetingDelay))
		buf := make([]byte, 4096)
		for {
			if _, err := conn.Read(buf); err != nil {
				break
			}
		}
		_ = conn.SetReadDeadline(time.Time{})
	}
	send("* OK [CAPABILITY %s] fake ready", f.caps(tlsDone))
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
		// State gates, as a real server enforces them: no LOGIN or
		// AUTHENTICATE before STARTTLS (LOGINDISABLED), and nothing
		// mailbox-shaped before authentication.
		switch verb {
		case "CAPABILITY", "STARTTLS", "LOGIN", "AUTHENTICATE", "ID",
			"NOOP", "LOGOUT":
		default:
			if !authed {
				send("%s NO not authenticated", tag)
				continue
			}
		}
		if (verb == "LOGIN" || verb == "AUTHENTICATE") && !tlsDone {
			send("%s NO [PRIVACYREQUIRED] STARTTLS required first", tag)
			continue
		}
		switch verb {
		case "CAPABILITY":
			send("* CAPABILITY %s", f.caps(tlsDone))
			send("%s OK capability done", tag)
		case "STARTTLS":
			if tlsDone {
				send("%s BAD TLS already active", tag)
				continue
			}
			send("%s OK begin TLS", tag)
			tlsConn := tls.Server(conn, f.tlsCfg)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			r = bufio.NewReader(conn)
			w = bufio.NewWriter(conn)
			tlsDone = true
		case "AUTHENTICATE":
			// AUTHENTICATE XOAUTH2 [initial-response]
			fields := strings.Fields(rest)
			initial := ""
			if len(fields) > 1 {
				initial = fields[1]
			}
			if len(fields) == 0 || !strings.EqualFold(fields[0], "XOAUTH2") {
				send("%s NO unsupported mechanism", tag)
				continue
			}
			if initial == "" {
				send("+ ")
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				initial = strings.TrimSpace(line)
			}
			raw, _ := base64.StdEncoding.DecodeString(initial)
			f.mu.Lock()
			f.AuthUsed = "XOAUTH2"
			f.loginCount++
			ok := f.OAuthToken != "" &&
				string(raw) == "user="+f.User+"\x01auth=Bearer "+f.OAuthToken+"\x01\x01"
			f.mu.Unlock()
			if ok {
				authed = true
				send("%s OK authenticate done", tag)
			} else {
				send("+ eyJzdGF0dXMiOiI0MDEifQ==")
				_, _ = r.ReadString('\n')
				send("%s NO [AUTHENTICATIONFAILED] bad token", tag)
			}
		case "LOGIN":
			user, pass := parseLogin(rest)
			f.mu.Lock()
			f.AuthUsed = "LOGIN"
			f.loginCount++
			f.mu.Unlock()
			if user == f.User && pass == f.Pass {
				authed = true
				send("%s OK login done", tag)
			} else {
				send("%s NO [AUTHENTICATIONFAILED] bad credentials", tag)
				f.mu.Lock()
				drop := f.dropAfterLoginNo
				f.mu.Unlock()
				if drop {
					return
				}
			}
		case "ID":
			idSeen = true
			f.mu.Lock()
			f.idCount++
			f.mu.Unlock()
			send(`* ID ("name" "fake" "version" "1.0")`)
			send("%s OK id done", tag)
		case "LIST":
			// Like real servers, special-use attributes are only
			// returned when the client asks (RETURN (SPECIAL-USE));
			// a plain LIST carries none.
			returnSpecial := strings.Contains(strings.ToUpper(rest), "SPECIAL-USE")
			f.mu.Lock()
			f.lastListReturnSpecialUse = returnSpecial
			for _, name := range f.order {
				attrs := `\HasNoChildren`
				if returnSpecial {
					if explicit := f.folders[name].attrs; len(explicit) > 0 {
						attrs += " " + strings.Join(explicit, " ")
					} else if attr, ok := specialAttrs[name]; ok {
						attrs += " " + attr
					}
				}
				send(`* LIST (%s) "/" %s`, attrs, quoteIMAP(encodeMailboxName(name)))
			}
			f.mu.Unlock()
			send("%s OK list done", tag)
		case "SELECT", "EXAMINE":
			name := decodeMailboxName(unquoteIMAP(strings.TrimSpace(rest)))
			f.mu.Lock()
			fld := f.folders[name]
			requireID, failSelect := f.requireID, f.failSelect[name]
			f.mu.Unlock()
			if fld == nil {
				send("%s NO no such mailbox", tag)
				continue
			}
			if requireID && !idSeen {
				send("%s NO [ALERT] Unsafe Login. Please contact kefu for help", tag)
				continue
			}
			if failSelect {
				send("%s NO select failed (injected)", tag)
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
				// HEADER <field> <value> filters on the raw header
				// containing the value (Message-Id lookups for
				// idempotent moves); anything else matches all.
				headerValue := ""
				if fields := strings.Fields(sub[1]); len(fields) >= 3 &&
					strings.EqualFold(fields[0], "HEADER") {
					headerValue = strings.Trim(strings.Join(fields[2:], " "), `"`)
				}
				f.mu.Lock()
				var uids []string
				var searchMsgs []Msg
				if fld := f.folders[selected]; fld != nil {
					searchMsgs = fld.msgs
				}
				for _, m := range searchMsgs {
					if headerValue != "" &&
						!strings.Contains(m.Raw, headerValue) {
						continue
					}
					uids = append(uids, strconv.Itoa(int(m.UID)))
				}
				f.mu.Unlock()
				send("* SEARCH %s", strings.Join(uids, " "))
				send("%s OK search done", tag)
			case "FETCH":
				f.serveFetch(send, w, selected, sub[1])
				send("%s OK fetch done", tag)
			case "STORE":
				f.serveStore(send, tag, selected, sub[1])
			case "EXPUNGE":
				if f.switchValue(func(f *IMAP) bool { return f.noUIDPlus }) {
					send("%s BAD UID EXPUNGE requires UIDPLUS", tag)
					continue
				}
				if f.switchValue(func(f *IMAP) bool { return f.failExpunge }) {
					send("%s NO expunge failed (injected)", tag)
					continue
				}
				want := parseUIDSet(strings.TrimSpace(sub[1]))
				f.serveExpunge(send, tag, selected, want)
			case "MOVE":
				f.serveMoveCopy(send, tag, selected, sub[1], true)
			case "COPY":
				f.serveMoveCopy(send, tag, selected, sub[1], false)
			default:
				send("%s BAD unknown uid command", tag)
			}
		case "FETCH":
			f.serveFetch(send, w, selected, rest)
			send("%s OK fetch done", tag)
		case "APPEND":
			f.serveAppend(send, r, tag, rest)
		case "STORE":
			f.serveStore(send, tag, selected, rest)
		case "EXPUNGE":
			f.serveExpunge(send, tag, selected, nil)
		case "MOVE":
			f.serveMoveCopy(send, tag, selected, rest, true)
		case "COPY":
			f.serveMoveCopy(send, tag, selected, rest, false)
		case "IDLE":
			if f.switchValue(func(f *IMAP) bool { return f.noIdle }) {
				send("%s BAD IDLE not supported", tag)
				continue
			}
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
					n := 0
					if fld := f.folders[selected]; fld != nil {
						n = len(fld.msgs)
					}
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

// AddFolder creates an extra folder (custom move targets in tests).
func (f *IMAP) AddFolder(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.folders[name] == nil {
		f.addFolder(name, uint32(2000+len(f.order)))
	}
}

// AddFolderWithAttrs creates a folder with explicit LIST attributes
// (returned only on RETURN (SPECIAL-USE), like a real server).
func (f *IMAP) AddFolderWithAttrs(name string, attrs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.folders[name] == nil {
		f.addFolder(name, uint32(2000+len(f.order)))
	}
	f.folders[name].attrs = attrs
}

// AddGmailLabels adds a Gmail-style label folder set: localized
// system labels under [Gmail]/ carrying \All / \Important /
// \Flagged / \Sent / \Drafts / \Trash / \Junk attributes.
func (f *IMAP) AddGmailLabels() {
	f.AddFolderWithAttrs("[Gmail]/所有邮件", `\All`)
	f.AddFolderWithAttrs("[Gmail]/重要", `\Important`)
	f.AddFolderWithAttrs("[Gmail]/已加星标", `\Flagged`)
	f.AddFolderWithAttrs("[Gmail]/已发送", `\Sent`)
	f.AddFolderWithAttrs("[Gmail]/草稿", `\Drafts`)
	f.AddFolderWithAttrs("[Gmail]/垃圾箱", `\Trash`)
	f.AddFolderWithAttrs("[Gmail]/垃圾邮件", `\Junk`)
}

// SetRequireID toggles the NetEase-style ID requirement.
func (f *IMAP) SetRequireID(v bool) { f.mu.Lock(); f.requireID = v; f.mu.Unlock() }

// SetGreetingDelay makes the greeting arrive late and silently
// discards client bytes sent before it (QQ-style race).
func (f *IMAP) SetGreetingDelay(d time.Duration) {
	f.mu.Lock()
	f.greetingDelay = d
	f.mu.Unlock()
}

// SetDropAfterLoginNo closes the connection after a LOGIN NO.
func (f *IMAP) SetDropAfterLoginNo(v bool) {
	f.mu.Lock()
	f.dropAfterLoginNo = v
	f.mu.Unlock()
}

// SetFailSelect toggles SELECT failure for one folder.
func (f *IMAP) SetFailSelect(folder string, v bool) {
	f.mu.Lock()
	f.failSelect[folder] = v
	f.mu.Unlock()
}

// LoginCount returns how many LOGIN/AUTHENTICATE attempts arrived.
func (f *IMAP) LoginCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.loginCount }

// IDCount returns how many ID commands arrived.
func (f *IMAP) IDCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.idCount }

// LastListReturnSpecialUse reports whether the last LIST requested
// RETURN (SPECIAL-USE).
func (f *IMAP) LastListReturnSpecialUse() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastListReturnSpecialUse
}

// RemoveFolder deletes a folder server-side (conflict injection).
func (f *IMAP) RemoveFolder(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.folders, name)
	kept := f.order[:0]
	for _, n := range f.order {
		if n != name {
			kept = append(kept, n)
		}
	}
	f.order = kept
}

// SetUIDValidity simulates a folder recreation (conflict injection).
func (f *IMAP) SetUIDValidity(folder string, validity uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fld := f.folders[folder]; fld != nil {
		fld.uidValidity = validity
	}
}

// serveMoveCopy handles [UID] MOVE|COPY <set> <folder>.
func (f *IMAP) serveMoveCopy(send func(string, ...any), tag, folder, rest string, move bool) {
	if !move && f.switchValue(func(f *IMAP) bool { return f.failCopy }) {
		send("%s NO copy failed (injected)", tag)
		return
	}
	fields := splitQuoted(rest)
	if len(fields) < 2 {
		send("%s BAD move/copy syntax", tag)
		return
	}
	want := parseUIDSet(fields[0])
	dest := decodeMailboxName(fields[1])
	f.mu.Lock()
	src, dst := f.folders[folder], f.folders[dest]
	if src == nil || dst == nil {
		f.mu.Unlock()
		send("%s NO [TRYCREATE] no such mailbox", tag)
		return
	}
	var srcUIDs, dstUIDs []string
	var expunged []int
	kept := src.msgs[:0]
	for i, m := range src.msgs {
		if want != nil && !want[m.UID] {
			kept = append(kept, m)
			continue
		}
		newUID := dst.uidNext()
		dst.msgs = append(dst.msgs, Msg{UID: newUID, Flags: append([]string(nil), m.Flags...),
			Raw: m.Raw, Date: m.Date})
		srcUIDs = append(srcUIDs, strconv.Itoa(int(m.UID)))
		dstUIDs = append(dstUIDs, strconv.Itoa(int(newUID)))
		if move {
			expunged = append(expunged, i+1)
		} else {
			kept = append(kept, m)
		}
	}
	src.msgs = kept
	validity := dst.uidValidity
	f.mu.Unlock()
	if move {
		for _, seq := range expunged {
			send("* %d EXPUNGE", seq)
		}
	}
	verb := "copy"
	if move {
		verb = "move"
	}
	if len(srcUIDs) > 0 {
		send("%s OK [COPYUID %d %s %s] %s done", tag, validity,
			strings.Join(srcUIDs, ","), strings.Join(dstUIDs, ","), verb)
	} else {
		send("%s OK %s done", tag, verb)
	}
}

// serveAppend handles APPEND <folder> [(flags)] {size} + literal.
func (f *IMAP) serveAppend(send func(string, ...any), r *bufio.Reader, tag, rest string) {
	fields := splitQuoted(rest)
	if len(fields) == 0 {
		send("%s BAD append syntax", tag)
		return
	}
	folder := decodeMailboxName(fields[0])
	var flags []string
	size := 0
	if i := strings.Index(rest, "("); i >= 0 {
		if j := strings.Index(rest[i:], ")"); j >= 0 {
			flags = strings.Fields(rest[i+1 : i+j])
		}
	}
	if i := strings.LastIndex(rest, "{"); i >= 0 {
		size, _ = strconv.Atoi(strings.TrimSuffix(rest[i+1:], "}"))
	}
	send("+ ready for literal")
	buf := make([]byte, size)
	read := 0
	for read < size {
		n, err := r.Read(buf[read:])
		if err != nil {
			return
		}
		read += n
	}
	_, _ = r.ReadString('\n') // trailing CRLF
	f.mu.Lock()
	fld := f.folders[folder]
	if fld == nil {
		f.mu.Unlock()
		send("%s NO no such mailbox", tag)
		return
	}
	uid := fld.uidNext()
	fld.msgs = append(fld.msgs, Msg{UID: uid, Flags: flags,
		Raw: string(buf), Date: time.Now()})
	validity := fld.uidValidity
	f.mu.Unlock()
	select {
	case f.idleCh <- struct{}{}:
	default:
	}
	send("%s OK [APPENDUID %d %d] append done", tag, validity, uid)
}

// serveStore handles [UID] STORE <set> +FLAGS.SILENT (\Deleted) etc.
func (f *IMAP) serveStore(send func(string, ...any), tag, folder, rest string) {
	setPart, _, _ := strings.Cut(rest, " ")
	want := parseUIDSet(setPart)
	var flags []string
	if i := strings.Index(rest, "("); i >= 0 {
		if j := strings.Index(rest[i:], ")"); j >= 0 {
			flags = strings.Fields(rest[i+1 : i+j])
		}
	}
	add := strings.Contains(rest, "+FLAGS")
	del := strings.Contains(rest, "-FLAGS")
	f.mu.Lock()
	if f.folders[folder] == nil {
		f.mu.Unlock()
		send("%s NO no such mailbox", tag)
		return
	}
	for i := range f.folders[folder].msgs {
		m := &f.folders[folder].msgs[i]
		if want != nil && !want[m.UID] {
			continue
		}
		switch {
		case add:
			for _, flag := range flags {
				found := false
				for _, have := range m.Flags {
					found = found || have == flag
				}
				if !found {
					m.Flags = append(m.Flags, flag)
				}
			}
		case del:
			kept := m.Flags[:0]
			for _, have := range m.Flags {
				drop := false
				for _, flag := range flags {
					drop = drop || have == flag
				}
				if !drop {
					kept = append(kept, have)
				}
			}
			m.Flags = kept
		default:
			m.Flags = flags
		}
	}
	f.mu.Unlock()
	send("%s OK store done", tag)
}

// serveExpunge removes \Deleted messages (only want UIDs when given).
func (f *IMAP) serveExpunge(send func(string, ...any), tag, folder string, want map[uint32]bool) {
	f.mu.Lock()
	fld := f.folders[folder]
	if fld == nil {
		f.mu.Unlock()
		send("%s NO no such mailbox", tag)
		return
	}
	kept := fld.msgs[:0]
	var expunged []int
	for i, m := range fld.msgs {
		deleted := false
		for _, flag := range m.Flags {
			deleted = deleted || flag == `\Deleted`
		}
		if deleted && (want == nil || want[m.UID]) {
			expunged = append(expunged, i+1)
			continue
		}
		kept = append(kept, m)
	}
	fld.msgs = kept
	f.mu.Unlock()
	for _, seq := range expunged {
		send("* %d EXPUNGE", seq)
	}
	send("%s OK expunge done", tag)
}

// folderMsgs returns a copy of one folder's messages for assertions.
func (f *IMAP) FolderMsgs(folder string) []Msg {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fld := f.folders[folder]; fld != nil {
		return append([]Msg(nil), fld.msgs...)
	}
	return nil
}

// serveFetch answers "UID FETCH <set> (<items>)" (rest = "<set> (<items>)").
// Supported items: UID, FLAGS, ENVELOPE, INTERNALDATE, RFC822.SIZE,
// BODYSTRUCTURE, BODY[]/BODY.PEEK[] and BODY[part]/BODY.PEEK[part].
func (f *IMAP) serveFetch(send func(string, ...any), w *bufio.Writer, folder, rest string) {
	setPart, items := rest, ""
	if i := strings.Index(rest, " "); i >= 0 {
		setPart, items = rest[:i], strings.ToUpper(rest[i+1:])
	}
	want := parseUIDSet(setPart)
	f.mu.Lock()
	var msgs []Msg
	if fld := f.folders[folder]; fld != nil {
		msgs = append([]Msg(nil), fld.msgs...)
	}
	f.mu.Unlock()
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].UID < msgs[j].UID })
	// Body section request, if any: BODY[] / BODY.PEEK[] / BODY.PEEK[2]...
	section, hasSection := "", false
	if i := strings.Index(items, "BODY"); i >= 0 {
		rest2 := items[i:]
		if j := strings.Index(rest2, "]"); j >= 0 {
			section, hasSection = rest2[:j+1], true
		}
	}
	for i, m := range msgs {
		if want != nil && !want[m.UID] {
			continue
		}
		fields := []string{fmt.Sprintf("UID %d", m.UID)}
		if strings.Contains(items, "FLAGS") {
			fields = append(fields, fmt.Sprintf("FLAGS (%s)", strings.Join(m.Flags, " ")))
		}
		if strings.Contains(items, "ENVELOPE") {
			fields = append(fields, "ENVELOPE "+envelopeOf(m.Raw))
		}
		if strings.Contains(items, "INTERNALDATE") {
			fields = append(fields, fmt.Sprintf("INTERNALDATE %q", m.Date.Format("02-Jan-2006 15:04:05 -0700")))
		}
		if strings.Contains(items, "RFC822.SIZE") {
			fields = append(fields, fmt.Sprintf("RFC822.SIZE %d", len(m.Raw)))
		}
		if strings.Contains(items, "BODYSTRUCTURE") {
			fields = append(fields, "BODYSTRUCTURE "+bodyStructureOf(m.Raw))
		}
		if hasSection {
			// Literal must be the last field for the client's parser.
			payload := sectionPayload(m.Raw, section)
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
	if strings.HasPrefix(inner, "HEADER") {
		// HEADER or HEADER.FIELDS (...): the header block; field
		// filtering is not emulated (clients parse what they get).
		if head, _, ok := strings.Cut(raw, "\r\n\r\n"); ok {
			return head + "\r\n\r\n"
		}
		return raw
	}
	if inner == "TEXT" {
		if _, body, ok := strings.Cut(raw, "\r\n\r\n"); ok {
			return body
		}
		return ""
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

// charsetReader converts a labelled charset to UTF-8 for header
// decoding, mirroring what a real server does for ENVELOPE fields.
func charsetReader(label string, input io.Reader) (io.Reader, error) {
	enc, err := ianaindex.MIME.Encoding(label)
	if enc == nil {
		enc, err = htmlindex.Get(label)
	}
	if enc == nil || err != nil {
		return nil, fmt.Errorf("unknown charset %q", label)
	}
	return enc.NewDecoder().Reader(input), nil
}

// GBKMessage builds a raw message whose subject (RFC 2047 encoded-word)
// and body (base64) are GBK, as legacy Chinese mail still arrives.
// Append it like any other raw message.
func GBKMessage(from, subject, body string) string {
	encode := func(text string) string {
		raw, _ := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(text))
		return base64.StdEncoding.EncodeToString(raw)
	}
	return "From: " + from + "\r\nTo: user@example.com\r\n" +
		"Subject: =?GBK?B?" + encode(subject) + "?=\r\n" +
		"Date: Mon, 22 Dec 2026 08:00:00 +0800\r\n" +
		"Message-Id: <gbk@example.com>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=gbk\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + encode(body) + "\r\n"
}

// envelopeOf builds an IMAP ENVELOPE from a raw message's headers.
func envelopeOf(raw string) string {
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		return `(NIL "" NIL NIL NIL NIL NIL NIL NIL NIL)`
	}
	h := msg.Header
	dec := &mime.WordDecoder{CharsetReader: charsetReader}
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

type SMTP struct {
	addr string
	User string
	Pass string
	// OAuthToken, when set, is the only XOAUTH2 bearer token accepted.
	OAuthToken string
	mechs      string // AUTH advertisement, e.g. "LOGIN" or "PLAIN LOGIN"
	startTLS   bool
	tlsCfg     *tls.Config

	mu       sync.Mutex
	AuthUsed string
	// captured submissions, in order.
	sent []Submission
	// rejectRcpt makes RCPT fail with 550; dropData closes the
	// connection mid-DATA without a final reply (ambiguous outcome).
	// Set via SetRejectRcpt/SetDropData.
	rejectRcpt bool
	dropData   bool
}

type Submission struct {
	From  string
	Rcpts []string
	Raw   string
}

func NewSMTP(t *testing.T, startTLS bool, mechs string) (*SMTP, *tls.Config) {
	t.Helper()
	serverTLS, clientTLS := TestTLS(t)
	f := &SMTP{User: "user@example.com", Pass: "auth-code-1234",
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

func (f *SMTP) HostPort() (string, int) {
	host, port, _ := net.SplitHostPort(f.addr)
	p, _ := strconv.Atoi(port)
	return host, p
}

func (f *SMTP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	send := func(format string, args ...any) {
		_, _ = fmt.Fprintf(w, format+"\r\n", args...)
		_ = w.Flush()
	}
	send("220 fake ESMTP ready")
	tlsDone := !f.startTLS
	authed := false
	var cur Submission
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
			if tlsDone {
				send("454 TLS already active")
				continue
			}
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
			if !tlsDone {
				send("530 Must issue a STARTTLS command first")
				continue
			}
			mech, initial, _ := strings.Cut(rest, " ")
			mech = strings.ToUpper(mech)
			f.mu.Lock()
			f.AuthUsed = mech
			f.mu.Unlock()
			ok := false
			switch mech {
			case "PLAIN":
				raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(initial))
				parts := strings.Split(string(raw), "\x00")
				ok = len(parts) == 3 && parts[1] == f.User && parts[2] == f.Pass
			case "XOAUTH2":
				raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(initial))
				ok = f.OAuthToken != "" &&
					string(raw) == "user="+f.User+"\x01auth=Bearer "+f.OAuthToken+"\x01\x01"
				if !ok {
					send("334 eyJzdGF0dXMiOiI0MDEifQ==")
					_, _ = r.ReadString('\n')
				}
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
				ok = string(user) == f.User && string(pass) == f.Pass
			}
			if ok {
				authed = true
				send("235 authentication successful")
			} else {
				send("535 authentication failed")
			}
		case "MAIL":
			if !authed {
				send("530 Authentication required")
				continue
			}
			cur = Submission{From: smtpAddr(rest)}
			send("250 OK")
		case "RCPT":
			if !authed {
				send("530 Authentication required")
				continue
			}
			if f.switchValue(func(f *SMTP) bool { return f.rejectRcpt }) {
				send("550 mailbox unavailable")
				continue
			}
			cur.Rcpts = append(cur.Rcpts, smtpAddr(rest))
			send("250 OK")
		case "DATA":
			if !authed {
				send("530 Authentication required")
				continue
			}
			send("354 end with <CR><LF>.<CR><LF>")
			var body strings.Builder
			for {
				dataLine, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if strings.TrimRight(dataLine, "\r\n") == "." {
					break
				}
				body.WriteString(strings.TrimPrefix(dataLine, "."))
			}
			if f.switchValue(func(f *SMTP) bool { return f.dropData }) {
				// Vanish after the final dot: the client cannot know
				// whether the message was accepted.
				return
			}
			cur.Raw = body.String()
			f.mu.Lock()
			f.sent = append(f.sent, cur)
			f.mu.Unlock()
			cur = Submission{}
			send("250 queued")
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

func smtpAddr(rest string) string {
	if i := strings.Index(rest, "<"); i >= 0 {
		if j := strings.Index(rest[i:], ">"); j >= 0 {
			return rest[i+1 : i+j]
		}
	}
	return strings.TrimSpace(rest)
}

// SetRejectRcpt toggles RCPT failure injection.
func (f *SMTP) SetRejectRcpt(v bool) {
	f.mu.Lock()
	f.rejectRcpt = v
	f.mu.Unlock()
}

// SetDropData toggles mid-DATA connection drop injection.
func (f *SMTP) SetDropData(v bool) {
	f.mu.Lock()
	f.dropData = v
	f.mu.Unlock()
}

func (f *SMTP) switchValue(get func(*SMTP) bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return get(f)
}

// submissions returns captured SMTP submissions.
func (f *SMTP) Submissions() []Submission {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Submission(nil), f.sent...)
}

// Modified UTF-7 mailbox names (RFC 3501 §5.1.3): non-ASCII folder
// names travel as &<modified-base64>- sequences. The fake stores
// Unicode names and converts at the wire, like a real server, so
// localized Gmail labels exercise the client's codec too.
func encodeMailboxName(name string) string {
	var out strings.Builder
	var run []rune
	flush := func() {
		if len(run) == 0 {
			return
		}
		var raw []byte
		for _, r := range run {
			raw = append(raw, byte(r>>8), byte(r))
		}
		encoded := base64.StdEncoding.EncodeToString(raw)
		encoded = strings.ReplaceAll(strings.TrimRight(encoded, "="), "/", ",")
		out.WriteString("&" + encoded + "-")
		run = nil
	}
	for _, r := range name {
		switch {
		case r == '&':
			flush()
			out.WriteString("&-")
		case r >= 0x20 && r <= 0x7e:
			flush()
			out.WriteRune(r)
		default:
			run = append(run, r)
		}
	}
	flush()
	return out.String()
}

func decodeMailboxName(name string) string {
	var out strings.Builder
	for i := 0; i < len(name); {
		if name[i] != '&' {
			out.WriteByte(name[i])
			i++
			continue
		}
		end := strings.IndexByte(name[i:], '-')
		if end < 0 {
			out.WriteString(name[i:])
			break
		}
		chunk := name[i+1 : i+end]
		if chunk == "" {
			out.WriteByte('&')
		} else {
			b64 := strings.ReplaceAll(chunk, ",", "/")
			for len(b64)%4 != 0 {
				b64 += "="
			}
			if raw, err := base64.StdEncoding.DecodeString(b64); err == nil {
				for j := 0; j+1 < len(raw); j += 2 {
					out.WriteRune(rune(raw[j])<<8 | rune(raw[j+1]))
				}
			} else {
				out.WriteString(name[i : i+end+1])
			}
		}
		i += end + 1
	}
	return out.String()
}
