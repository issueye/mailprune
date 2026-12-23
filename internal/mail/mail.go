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
