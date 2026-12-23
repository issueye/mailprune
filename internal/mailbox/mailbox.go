// Package mailbox is the business layer the UI calls: account lifecycle
// and connection testing. It owns validation and the test-before-save rule.
package mailbox

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/store"
)

// Service is the mailbox business layer.
type Service struct {
	store  *store.Store
	tester provider.Tester
	syncer provider.Syncer
	log    *logging.Logger

	// PollInterval is the IDLE fallback / watch restart cadence.
	PollInterval time.Duration
	// AttachmentsDir is the content-addressed attachment store root.
	AttachmentsDir string
	// Sender overrides the write adapter; nil derives it from the
	// syncer when it implements provider.Sender (the generic does).
	Sender provider.Sender
	// Operator overrides the write-back adapter; nil derives it from
	// the syncer when it implements provider.Operator.
	Operator provider.Operator
	// OAuth overrides the authorization flow (tests inject fake
	// endpoints); nil uses the real provider endpoints.
	OAuth *provider.OAuthFlow
	// NotifyPrefs gates new-mail notifications; OnNotify presents one
	// (system notification + banner) and must not block.
	NotifyPrefs NotifyPrefs
	OnNotify    func(Notification)

	mu           sync.Mutex
	opsMu        sync.Mutex // serializes pending-op replay (kick vs worker)
	statuses     map[int64]SyncStatus
	tokens       map[int64]tokenCacheEntry
	engineCtx    context.Context
	engineCancel context.CancelFunc
	workers      map[int64]bool
}

// New wires the service. syncer may be nil (tests of account lifecycle).
func New(st *store.Store, tester provider.Tester, syncer provider.Syncer, log *logging.Logger) *Service {
	if log == nil {
		log = logging.Discard()
	}
	return &Service{store: st, tester: tester, syncer: syncer, log: log,
		NotifyPrefs: NotifyPrefs{Enabled: true, QuietStart: 22, QuietEnd: 8},
		statuses:    map[int64]SyncStatus{}, tokens: map[int64]tokenCacheEntry{}}
}

// Presets returns the service presets for the add-account form.
func (s *Service) Presets() []provider.Preset { return provider.Presets() }

// PresetForEmail matches a preset by address domain.
func (s *Service) PresetForEmail(email string) (provider.Preset, bool) {
	return provider.PresetForEmail(email)
}

// AccountInput is the add/edit form.
type AccountInput struct {
	Settings mail.Settings
	Secret   string
}

// TestResult is a successful connection test.
type TestResult struct {
	Folders []mail.Folder
}

// normalize fills preset defaults for empty fields and validates.
func normalize(input AccountInput) (AccountInput, error) {
	input.Settings.Email = strings.TrimSpace(input.Settings.Email)
	if !strings.Contains(input.Settings.Email, "@") {
		return input, fmt.Errorf("邮箱地址不完整")
	}
	// Fill preset defaults field by field: the form sends hosts and ports
	// explicitly but may leave security/auth empty, and coupling the fill
	// to an empty host silently dropped STARTTLS for presets that need it.
	if preset, ok := provider.PresetByKind(input.Settings.ProviderKind); ok {
		def := preset.Settings(input.Settings.Email)
		if input.Settings.IMAPHost == "" {
			input.Settings.IMAPHost = def.IMAPHost
		}
		if input.Settings.IMAPPort <= 0 {
			input.Settings.IMAPPort = def.IMAPPort
		}
		if input.Settings.IMAPSecurity == "" {
			input.Settings.IMAPSecurity = def.IMAPSecurity
		}
		if input.Settings.SMTPHost == "" {
			input.Settings.SMTPHost = def.SMTPHost
		}
		if input.Settings.SMTPPort <= 0 {
			input.Settings.SMTPPort = def.SMTPPort
		}
		if input.Settings.SMTPSecurity == "" {
			input.Settings.SMTPSecurity = def.SMTPSecurity
		}
		if input.Settings.AuthKind == "" {
			input.Settings.AuthKind = def.AuthKind
		}
	}
	if input.Settings.ProviderKind == "" {
		input.Settings.ProviderKind = provider.ManualKind
	}
	if input.Settings.IMAPHost == "" || input.Settings.SMTPHost == "" {
		return input, fmt.Errorf("请填写 IMAP 与 SMTP 服务器")
	}
	if input.Settings.IMAPPort <= 0 {
		input.Settings.IMAPPort = 993
	}
	if input.Settings.SMTPPort <= 0 {
		input.Settings.SMTPPort = 465
	}
	if input.Settings.IMAPSecurity == "" {
		input.Settings.IMAPSecurity = mail.SecurityTLS
	}
	if input.Settings.SMTPSecurity == "" {
		input.Settings.SMTPSecurity = mail.SecurityTLS
	}
	if input.Settings.AuthKind == "" {
		input.Settings.AuthKind = mail.AuthPassword
	}
	return input, nil
}

// TestConnection verifies IMAP (login + folders) and SMTP (login) without saving.
func (s *Service) TestConnection(ctx context.Context, input AccountInput) (TestResult, error) {
	input, err := normalize(input)
	if err != nil {
		return TestResult{}, err
	}
	if input.Secret == "" {
		return TestResult{}, fmt.Errorf("请填写密码或授权码")
	}
	folders, err := s.tester.TestIMAP(ctx, input.Settings, input.Secret)
	if err != nil {
		return TestResult{}, err
	}
	if err := s.tester.TestSMTP(ctx, input.Settings, input.Secret); err != nil {
		return TestResult{}, err
	}
	return TestResult{Folders: folders}, nil
}

// AddAccount tests the connection first and only then saves, so a stored
// account is one that demonstrably logged in.
func (s *Service) AddAccount(ctx context.Context, input AccountInput) (store.Account, TestResult, error) {
	result, err := s.TestConnection(ctx, input)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	normalized, _ := normalize(input)
	account, err := s.store.CreateAccount(normalized.Settings, normalized.Secret)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	s.log.Info("Account added", map[string]any{"email": account.Settings.Email, "folders": len(result.Folders)})
	s.ensureWorker(account.ID)
	return account, result, nil
}

// ListAccounts returns accounts with masked secrets.
func (s *Service) ListAccounts(ctx context.Context) ([]store.Account, error) {
	return s.store.ListAccounts()
}

// UpdateAccount rewrites an account; an empty secret keeps the stored one.
// It does not re-test: editing a label must not require the server.
func (s *Service) UpdateAccount(ctx context.Context, id int64, input AccountInput, enabled bool) (store.Account, error) {
	normalized, err := normalize(input)
	if err != nil {
		return store.Account{}, err
	}
	return s.store.UpdateAccount(id, normalized.Settings, normalized.Secret, enabled)
}

// DeleteAccount removes an account, its stored credential, its FTS
// entries (store-side) and its attachment files. Content-addressed
// files another account or draft still references are kept.
func (s *Service) DeleteAccount(ctx context.Context, id int64) error {
	candidates, _ := s.store.AccountAttachmentPaths(id)
	if err := s.store.DeleteAccount(id); err != nil {
		return err
	}
	s.pruneAttachmentFiles(candidates)
	s.log.Info("Account deleted", map[string]any{"id": id})
	return nil
}
