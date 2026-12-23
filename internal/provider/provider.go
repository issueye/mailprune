// Package provider holds service presets and the protocol adapters.
// Provider-private semantics (special-folder naming, auth quirks) are
// resolved here and mapped onto internal/mail's neutral types.
package provider

import (
	"context"
	"strings"

	"github.com/learningdog1/mailprune/internal/mail"
)

// Preset is one service's connection defaults.
type Preset struct {
	Kind         string
	Name         string
	Domains      []string
	IMAPHost     string
	IMAPPort     int
	IMAPSecurity mail.Security
	SMTPHost     string
	SMTPPort     int
	SMTPSecurity mail.Security
	AuthKind     mail.AuthKind
	// SecretHint tells the user what credential to paste.
	SecretHint string
	// OAuth reports whether the preset supports OAuth2 login with a
	// user-supplied client_id (endpoints live in oauth.go).
	OAuth bool
	// OAuthClientSecretRequired: the token endpoint also demands
	// the desktop app's client_secret (not actually secret).
	OAuthClientSecretRequired bool
}

// ManualKind is the bring-your-own-servers preset.
const ManualKind = "manual"

var presets = []Preset{
	{Kind: "gmail", Name: "Gmail", Domains: []string{"gmail.com", "googlemail.com"},
		IMAPHost: "imap.gmail.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.gmail.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthAppPassword, OAuth: true, OAuthClientSecretRequired: true, SecretHint: "Google 应用专用密码（需先开启两步验证），或用下方 OAuth 登录"},
	{Kind: "outlook", Name: "Outlook", Domains: []string{"outlook.com", "hotmail.com", "live.com", "msn.com"},
		IMAPHost: "outlook.office365.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.office365.com", SMTPPort: 587, SMTPSecurity: mail.SecurityStartTLS,
		AuthKind: mail.AuthPassword, OAuth: true, SecretHint: "账号密码，或用下方 OAuth 登录（推荐）"},
	{Kind: "qq", Name: "QQ 邮箱", Domains: []string{"qq.com", "foxmail.com"},
		IMAPHost: "imap.qq.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.qq.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthAppPassword, SecretHint: "QQ 邮箱授权码（设置 → 账户 → 开启 IMAP/SMTP 后生成）"},
	{Kind: "163", Name: "163 邮箱", Domains: []string{"163.com"},
		IMAPHost: "imap.163.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.163.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthAppPassword, SecretHint: "163 客户端授权密码"},
	{Kind: "126", Name: "126 邮箱", Domains: []string{"126.com"},
		IMAPHost: "imap.126.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.126.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthAppPassword, SecretHint: "126 客户端授权密码"},
	{Kind: "icloud", Name: "iCloud", Domains: []string{"icloud.com", "me.com", "mac.com"},
		IMAPHost: "imap.mail.me.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.mail.me.com", SMTPPort: 587, SMTPSecurity: mail.SecurityStartTLS,
		AuthKind: mail.AuthAppPassword, SecretHint: "Apple 专用密码（appleid.apple.com 生成）"},
	{Kind: ManualKind, Name: "企业邮 / 手动配置",
		IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthPassword, SecretHint: "邮箱密码或授权码"},
}

// Presets returns every preset, manual last.
func Presets() []Preset { return append([]Preset(nil), presets...) }

// PresetByKind returns the preset for a kind.
func PresetByKind(kind string) (Preset, bool) {
	for _, p := range presets {
		if p.Kind == kind {
			return p, true
		}
	}
	return Preset{}, false
}

// PresetForEmail matches a preset by the address's domain.
func PresetForEmail(email string) (Preset, bool) {
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return Preset{}, false
	}
	domain := strings.ToLower(strings.TrimSpace(email[at+1:]))
	for _, p := range presets {
		for _, d := range p.Domains {
			if domain == d {
				return p, true
			}
		}
	}
	return Preset{}, false
}

// Settings builds connection settings from the preset for one address.
func (p Preset) Settings(email string) mail.Settings {
	return mail.Settings{
		Email:        email,
		ProviderKind: p.Kind,
		IMAPHost:     p.IMAPHost, IMAPPort: p.IMAPPort, IMAPSecurity: p.IMAPSecurity,
		SMTPHost: p.SMTPHost, SMTPPort: p.SMTPPort, SMTPSecurity: p.SMTPSecurity,
		AuthKind: p.AuthKind,
	}
}

// Tester verifies an account can actually log in. Implementations must
// never log the secret.
type Tester interface {
	// TestIMAP logs in and lists folders with special-use mapping.
	TestIMAP(ctx context.Context, settings mail.Settings, secret string) ([]mail.Folder, error)
	// TestSMTP connects and authenticates without sending.
	TestSMTP(ctx context.Context, settings mail.Settings, secret string) error
}
