// Package mail is the protocol-neutral model: accounts, folders and (later)
// messages in terms no single provider owns. Provider-private semantics are
// mapped onto these types inside internal/provider and never leak past it.
package mail

import "strings"

// Security is how a connection is encrypted. Plaintext is not an option.
type Security string

const (
	// SecurityTLS is implicit TLS from the first byte.
	SecurityTLS Security = "tls"
	// SecurityStartTLS upgrades a plaintext greeting to TLS, and must succeed.
	SecurityStartTLS Security = "starttls"
)

// AuthKind is how an account authenticates.
type AuthKind string

const (
	AuthPassword    AuthKind = "password"
	AuthAppPassword AuthKind = "app_password"
	// AuthOAuth2 authenticates with an OAuth2 access token (XOAUTH2);
	// the refresh token is stored encrypted, never in Settings.
	AuthOAuth2 AuthKind = "oauth2"
)

// ProxyKind is the tunnel protocol of a network proxy.
type ProxyKind string

const (
	ProxySOCKS5 ProxyKind = "socks5"
	ProxyHTTP   ProxyKind = "http" // HTTP CONNECT tunnel
)

// ProxyMode is how an account picks its proxy: the global setting,
// always direct, or its own custom proxy.
type ProxyMode string

const (
	ProxyInherit ProxyMode = "inherit"
	ProxyDirect  ProxyMode = "direct"
	ProxyCustom  ProxyMode = "custom"
)

// Proxy is one proxy endpoint. Password is a credential: it is only
// populated on the connection path (decrypted by the mailbox layer
// right before dialing, or typed into a form); stored reads always
// leave it empty and expose a mask instead. Never log a Proxy.
type Proxy struct {
	Kind     ProxyKind
	Host     string
	Port     int
	Username string
	Password string
}

// Enabled reports whether this proxy should be dialed through.
func (p Proxy) Enabled() bool { return p.Kind != "" && p.Host != "" && p.Port != 0 }

// Settings is one account's connection configuration, without the secret.
type Settings struct {
	Email        string
	DisplayName  string
	ProviderKind string
	IMAPHost     string
	IMAPPort     int
	IMAPSecurity Security
	SMTPHost     string
	SMTPPort     int
	SMTPSecurity Security
	AuthKind     AuthKind
	// OAuthClientID is the user-registered desktop app id (not a
	// secret); only set when AuthKind is AuthOAuth2.
	OAuthClientID string
	// ProxyMode picks the account's proxy (inherit/direct/custom);
	// empty means inherit. Proxy holds the custom proxy when the
	// mode is custom. On the connection path the mailbox layer
	// resolves the mode and rewrites Proxy to the effective proxy
	// (zero value = direct), password included; the provider layer
	// only ever dials through Settings.Proxy as given.
	ProxyMode ProxyMode
	Proxy     Proxy
}

// SpecialUse classifies a folder's role, provider-neutrally.
type SpecialUse string

const (
	SpecialNone    SpecialUse = ""
	SpecialInbox   SpecialUse = "inbox"
	SpecialSent    SpecialUse = "sent"
	SpecialDrafts  SpecialUse = "drafts"
	SpecialTrash   SpecialUse = "trash"
	SpecialJunk    SpecialUse = "junk"
	SpecialArchive SpecialUse = "archive"
	// Virtual system views (all-mail / important / starred). They
	// duplicate messages that live in real folders, so they are
	// classified but never synced (Folder.Excluded); all-mail still
	// serves as the archive target on label-based servers.
	SpecialAll       SpecialUse = "all"
	SpecialImportant SpecialUse = "important"
	SpecialFlagged   SpecialUse = "flagged"
)

// Folder is one mailbox folder as listed by the server.
type Folder struct {
	Name      string
	Delimiter rune
	Special   SpecialUse
	// Selectable is false for container-only folders (\Noselect).
	Selectable bool
	// Excluded marks a virtual system view that must not be synced:
	// its messages already live in real folders, and syncing it would
	// double bodies, counts and search hits.
	Excluded bool
}

// Attachment is one attachment's metadata, recorded from BODYSTRUCTURE
// at sync time. The bytes are fetched on demand by PartID (the IMAP
// body-part path, e.g. "2" or "1.2") and decoded per Encoding.
type Attachment struct {
	PartID   string
	Filename string
	MimeType string
	Size     int64
	// ContentID is the part's Content-ID without angle brackets, for
	// inline images referenced from HTML.
	ContentID string
	Encoding  string
	Inline    bool
}

// Link is one hyperlink found in a body. Domain is the real target host,
// shown next to the link text so a spoofed label cannot hide it.
type Link struct {
	Text   string
	URL    string
	Domain string
}

// BodyContent is one fetched body: plain text (HTML converted), whether
// remote images were blocked, and the links it carries.
type BodyContent struct {
	Text string
	// HTML is the raw text/html part (unsanitized; the UI sanitizes
	// before rendering in the WebView), empty for plain-text mail.
	HTML         string
	RemoteImages bool
	Links        []Link
	// References and the address headers ride along from the raw
	// headers, which the envelope sync cannot see (References, Bcc)
	// or may have missed.
	References  string
	ToAddrs     string
	CcAddrs     string
	BccAddrs    string
	ReplyToName string
	ReplyToAddr string
}

// Message is one synced message: envelope, flags and attachment
// metadata from sync; BodyText is filled only once the body has been
// fetched (progressively in the background, or on open). Remote images
// are never loaded, only flagged so the UI can say they were blocked.
type Message struct {
	UID       uint32
	MessageID string
	Subject   string
	FromName  string
	FromAddr  string
	// ReplyToName/ReplyToAddr are the Reply-To header's first
	// address; replies go there in preference to From.
	ReplyToName string
	ReplyToAddr string
	ToAddrs     string
	CcAddrs     string
	BccAddrs    string
	// References is the space-separated Message-ID chain from the
	// References header, angle brackets kept, for reply threading.
	References    string
	DateUnixMilli int64
	Snippet       string
	BodyText      string
	// BodyHTML is the raw HTML part for WebView rendering; filled
	// only in detail queries, like BodyText.
	BodyHTML       string
	BodyFetched    bool
	RemoteImages   bool
	ImagesAllowed  bool
	Links          []Link
	Seen           bool
	Flagged        bool
	HasAttachments bool
	Size           int64
	Attachments    []Attachment
}

// FlagState is the current flag truth for one present message, used to
// reconcile flags and deletions without refetching bodies.
type FlagState struct {
	UID     uint32
	Seen    bool
	Flagged bool
}

// FolderCursor is what the store already knows about a folder, so sync
// fetches only newer UIDs. A UIDValidity change invalidates the cursor.
type FolderCursor struct {
	UIDValidity uint32
	MaxUID      uint32
	// MinUID is the oldest stored UID; present UIDs below it are
	// older mail not yet backfilled (the initial-fetch cap).
	MinUID uint32
	// Stored is how many messages are stored for the folder.
	Stored int
	// Synced reports whether the folder has ever completed a sync.
	// It distinguishes "synced and empty" (the first arrival is
	// news) from "never synced" (everything is history), which
	// MaxUID alone cannot.
	Synced bool
}

// FolderSync is one folder's sync outcome: the full present-UID flag
// set (deletions are UIDs missing from it) plus newly fetched messages.
type FolderSync struct {
	Folder      Folder
	UIDValidity uint32
	UIDNext     uint32
	Present     []FlagState
	New         []Message
	// PresentPartial: Present is only the flags of New (a later
	// envelope batch of the same folder), not the folder's full
	// present set — the store must not delete anything for it.
	PresentPartial bool
	// ServerTotal/ServerUnread count every message on the server,
	// including older mail not yet backfilled, so unread badges
	// never under-report because of the initial-fetch cap.
	ServerTotal  int
	ServerUnread int
	// UnsyncedOlder is how many present messages are still not
	// stored (older than the backfill frontier).
	UnsyncedOlder int
	// Partial: more envelopes remain for this folder (new beyond
	// the round's chunk, or older backfill); the next round
	// continues where this one stopped.
	Partial bool
	// Backfill: New holds older mail being backfilled, not fresh
	// arrivals (no new-mail notification).
	Backfill bool
}

// SyncResult is one account's whole sync outcome. Listed is every
// folder the server listed (excluded virtual views included), so the
// caller can prune vanished folders even when some folder failed;
// Folders holds the per-folder outcomes that completed (a folder may
// appear several times, one per envelope batch).
type SyncResult struct {
	Folders []FolderSync
	Listed  []Folder
	// Partial: at least one folder still has envelopes to fetch;
	// the next round continues progressively.
	Partial bool
}

// Address is one mailbox address with an optional display name.
type Address struct {
	Name string
	Addr string
}

// String renders "Name <addr>" or the bare address. A display name
// containing specials (a comma above all: "Doe, John") is quoted with
// backslash escapes, so the result always parses back as one address
// in a comma-separated list instead of splitting at the comma.
func (a Address) String() string {
	if a.Name == "" {
		return a.Addr
	}
	name := a.Name
	if strings.ContainsAny(name, `",;<>@[\]()`) ||
		strings.TrimSpace(name) != name {
		escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name)
		name = `"` + escaped + `"`
	}
	return name + " <" + a.Addr + ">"
}

// OutgoingAttachment is one file riding on an outgoing message; Data is
// the raw bytes (base64 happens at MIME build time).
type OutgoingAttachment struct {
	Filename string
	MimeType string
	Data     []byte
}

// Outgoing is one message being composed/sent, protocol-neutral.
// InReplyTo and References carry Message-IDs with angle brackets.
type Outgoing struct {
	From        Address
	To          []Address
	Cc          []Address
	Bcc         []Address
	Subject     string
	Text        string
	Attachments []OutgoingAttachment
	InReplyTo   string
	References  []string
	// MessageID is generated at build time when empty.
	MessageID string
}

// OpKind is one local mailbox operation queued for replay (P4).
// Delete and Archive are moves to the trash/archive special folder,
// resolved by name at enqueue or by special use at replay; Purge is
// the permanent expunge used inside the trash.
type OpKind string

const (
	OpMarkSeen   OpKind = "mark_seen"
	OpMarkUnseen OpKind = "mark_unseen"
	OpFlag       OpKind = "flag"
	OpUnflag     OpKind = "unflag"
	OpMove       OpKind = "move"
	OpDelete     OpKind = "delete"
	OpArchive    OpKind = "archive"
	OpPurge      OpKind = "purge"
)

// IsFlag reports whether the op only changes flags in place.
func (k OpKind) IsFlag() bool {
	switch k {
	case OpMarkSeen, OpMarkUnseen, OpFlag, OpUnflag:
		return true
	}
	return false
}

// RemoteOp is one queued operation in protocol-neutral terms. Folder
// and UID identify the message on the server; UIDValidity guards
// against the folder having been recreated since enqueue.
type RemoteOp struct {
	Kind          OpKind
	Folder        string
	UID           uint32
	UIDValidity   uint32
	TargetFolder  string
	TargetSpecial SpecialUse
	// MessageID identifies the message across folders, so a move
	// retry can tell "already copied/moved" from "not there yet"
	// and never create a duplicate copy.
	MessageID string
	// Attempts is how many counted replays already failed; a
	// vanished source on a retry is ambiguous (the previous
	// attempt may have completed it), on a first attempt it is a
	// plain conflict.
	Attempts int
	// CopyDone records that a previous move attempt confirmed the
	// COPY into the target but failed before removing the source;
	// the retry must not copy a second time.
	CopyDone bool
}

// OpStatus is one replay outcome. Conflict is terminal until a human
// retries or dismisses it; Failed is transient and backs off.
type OpStatus string

const (
	OpApplied  OpStatus = "applied"
	OpConflict OpStatus = "conflict"
	OpFailed   OpStatus = "failed"
	// OpDeferred means the op was not attempted at all because an
	// earlier op in the same account queue failed: replay is
	// strict FIFO and later ops never overtake a failed earlier
	// one. Deferred ops keep their attempt count and backoff.
	OpDeferred OpStatus = "deferred"
)

// OpOutcome is the per-operation replay result, in request order.
type OpOutcome struct {
	Status OpStatus
	Err    string
	// Connection marks a connectivity failure (offline, DNS,
	// timeout, dropped connection) rather than a server refusal:
	// it does not count against the attempt cap, so a long
	// offline stretch never parks the queue as conflicts.
	Connection bool
	// Copied marks a move whose COPY into the target was
	// confirmed before a later step failed; persisted so the
	// retry finishes the move instead of duplicating the copy.
	Copied bool
}
