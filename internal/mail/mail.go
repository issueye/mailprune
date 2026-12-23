// Package mail is the protocol-neutral model: accounts, folders and (later)
// messages in terms no single provider owns. Provider-private semantics are
// mapped onto these types inside internal/provider and never leak past it.
package mail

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
	// AuthOAuth2 is reserved for the OAuth phase; not usable yet.
	AuthOAuth2 AuthKind = "oauth2"
)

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
)

// Folder is one mailbox folder as listed by the server.
type Folder struct {
	Name      string
	Delimiter rune
	Special   SpecialUse
	// Selectable is false for container-only folders (\Noselect).
	Selectable bool
}

// Attachment is one attachment's metadata. Bodies are fetched on demand
// in a later phase; sync only records what exists.
type Attachment struct {
	Filename string
	MimeType string
	Size     int64
}

// Message is one synced message: envelope, flags and the plain-text body
// (HTML is converted to text at sync time; remote images are never
// loaded, only flagged so the UI can say they were blocked).
type Message struct {
	UID            uint32
	MessageID      string
	Subject        string
	FromName       string
	FromAddr       string
	ToAddrs        string
	DateUnixMilli  int64
	Snippet        string
	BodyText       string
	RemoteImages   bool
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
}

// FolderSync is one folder's sync outcome: the full present-UID flag
// set (deletions are UIDs missing from it) plus newly fetched messages.
type FolderSync struct {
	Folder      Folder
	UIDValidity uint32
	UIDNext     uint32
	Present     []FlagState
	New         []Message
}

// SyncResult is one account's whole sync outcome.
type SyncResult struct {
	Folders []FolderSync
}
