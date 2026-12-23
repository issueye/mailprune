// Package mailbox is the business layer the UI calls: account lifecycle
// and connection testing. It owns validation and the test-before-save rule.
package mailbox

import (
	"context"
	"fmt"
	"net"
	stdmail "net/mail"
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
	// OnBodiesBackfilled fires after a background body-backfill
	// round lands bodies, so the UI can refresh snippets. Must not
	// block.
	OnBodiesBackfilled func(accountID int64)
	// OnStateChanged fires after background work changes what the
	// UI shows — a sync round (new mail, flags, deletions, status),
	// an offline-op replay, an outbox pass — so the list, folders
	// and badges refresh without waiting for a manual action or a
	// new-mail notification. Must not block; the UI coalesces.
	OnStateChanged func(accountID int64)
	// WorkerBackoff is the first retry delay after a failed sync
	// round (credential failures included); it doubles to a cap.
	WorkerBackoff time.Duration

	mu sync.Mutex
	// Per-account mutexes: sync rounds for one account never run
	// concurrently (worker vs manual vs re-auth kick), op replay
	// serializes per account without a slow account blocking the
	// others, and draft server-sync/delete serialize per draft.
	syncLocks       keyedMutex
	opsLocks        keyedMutex
	draftLocks      keyedMutex
	statuses        map[int64]SyncStatus
	tokens          map[int64]tokenCacheEntry
	tokenCalls      map[int64]*tokenCall
	engineCtx       context.Context
	engineCancel    context.CancelFunc
	workers         map[int64]*workerState
	backfillRunning map[int64]bool
}

// workerState is one account's background sync worker.
type workerState struct {
	cancel context.CancelFunc
	wake   chan struct{}
	done   chan struct{}
}

// New wires the service. syncer may be nil (tests of account lifecycle).
func New(st *store.Store, tester provider.Tester, syncer provider.Syncer, log *logging.Logger) *Service {
	if log == nil {
		log = logging.Discard()
	}
	return &Service{store: st, tester: tester, syncer: syncer, log: log,
		// Notifications on, quiet hours on by default (22 → 8):
		// a mail client that pops up at 3am by default is wrong.
		NotifyPrefs: NotifyPrefs{Enabled: true, QuietHours: true, QuietStart: 22, QuietEnd: 8},
		statuses:    map[int64]SyncStatus{}, tokens: map[int64]tokenCacheEntry{},
		tokenCalls: map[int64]*tokenCall{}, workers: map[int64]*workerState{},
		backfillRunning: map[int64]bool{}}
}

// keyedMutex is a set of mutexes by id (account or draft), created
// on demand. Entries are never removed: ids are few and bounded by
// accounts/drafts the user has had.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[int64]*sync.Mutex
}

// lock acquires the mutex for id and returns its unlock func.
func (k *keyedMutex) lock(id int64) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[int64]*sync.Mutex{}
	}
	m, ok := k.locks[id]
	if !ok {
		m = &sync.Mutex{}
		k.locks[id] = m
	}
	k.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// notifyStateChanged fires OnStateChanged if wired.
func (s *Service) notifyStateChanged(accountID int64) {
	if s.OnStateChanged != nil {
		s.OnStateChanged(accountID)
	}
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
	// OAuthClientSecret is the desktop app's client_secret (not
	// actually secret for installed apps; still encrypted at rest
	// and never shown back). Only for OAuth accounts whose
	// provider requires it.
	OAuthClientSecret string
}

// TestResult is a successful connection test.
type TestResult struct {
	Folders []mail.Folder
}

// normalize fills preset defaults for empty fields and validates
// everything else strictly: a malformed account must fail here with
// a clear message, not later as a cryptic login error or a bricked
// stored account.
func normalize(input AccountInput) (AccountInput, error) {
	input.Settings.Email = strings.ToLower(strings.TrimSpace(input.Settings.Email))
	if addr, err := stdmail.ParseAddress(input.Settings.Email); err != nil ||
		addr.Address != input.Settings.Email ||
		!strings.Contains(input.Settings.Email, "@") {
		return input, fmt.Errorf("邮箱地址不完整或格式不正确")
	}
	local, domain, _ := strings.Cut(input.Settings.Email, "@")
	if local == "" || domain == "" || strings.Contains(domain, "..") ||
		strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return input, fmt.Errorf("邮箱地址不完整或格式不正确")
	}
	input.Settings.DisplayName = strings.TrimSpace(input.Settings.DisplayName)
	input.Settings.ProviderKind = strings.ToLower(strings.TrimSpace(input.Settings.ProviderKind))
	input.Settings.IMAPHost = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(input.Settings.IMAPHost)), ".")
	input.Settings.SMTPHost = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(input.Settings.SMTPHost)), ".")
	input.Settings.IMAPSecurity = mail.Security(strings.ToLower(strings.TrimSpace(string(input.Settings.IMAPSecurity))))
	input.Settings.SMTPSecurity = mail.Security(strings.ToLower(strings.TrimSpace(string(input.Settings.SMTPSecurity))))
	input.Settings.AuthKind = mail.AuthKind(strings.ToLower(strings.TrimSpace(string(input.Settings.AuthKind))))
	input.Settings.OAuthClientID = strings.TrimSpace(input.Settings.OAuthClientID)
	input.Secret = strings.TrimSpace(input.Secret)
	input.OAuthClientSecret = strings.TrimSpace(input.OAuthClientSecret)
	if input.Settings.ProviderKind == "" {
		input.Settings.ProviderKind = provider.ManualKind
	}
	preset, known := provider.PresetByKind(input.Settings.ProviderKind)
	if !known {
		return input, fmt.Errorf("未知服务商类型 %q", input.Settings.ProviderKind)
	}
	// Fill preset defaults field by field: the form sends hosts and
	// ports explicitly but may leave security/auth empty, and
	// coupling the fill to an empty host silently dropped STARTTLS
	// for presets that need it.
	def := preset.Settings(input.Settings.Email)
	if input.Settings.IMAPHost == "" {
		input.Settings.IMAPHost = def.IMAPHost
	}
	if input.Settings.IMAPPort == 0 {
		input.Settings.IMAPPort = def.IMAPPort
	}
	if input.Settings.IMAPSecurity == "" {
		input.Settings.IMAPSecurity = def.IMAPSecurity
	}
	if input.Settings.SMTPHost == "" {
		input.Settings.SMTPHost = def.SMTPHost
	}
	if input.Settings.SMTPPort == 0 {
		input.Settings.SMTPPort = def.SMTPPort
	}
	if input.Settings.SMTPSecurity == "" {
		input.Settings.SMTPSecurity = def.SMTPSecurity
	}
	if input.Settings.AuthKind == "" {
		input.Settings.AuthKind = def.AuthKind
	}
	if input.Settings.IMAPHost == "" || input.Settings.SMTPHost == "" {
		return input, fmt.Errorf("请填写 IMAP 与 SMTP 服务器")
	}
	for _, host := range []struct{ label, value string }{
		{"IMAP", input.Settings.IMAPHost}, {"SMTP", input.Settings.SMTPHost},
	} {
		if err := validateHost(host.value); err != nil {
			return input, fmt.Errorf("%s 服务器地址不正确：%v", host.label, err)
		}
	}
	if input.Settings.IMAPPort == 0 {
		input.Settings.IMAPPort = 993
	}
	if input.Settings.SMTPPort == 0 {
		input.Settings.SMTPPort = 465
	}
	for _, port := range []struct {
		label string
		value int
	}{{"IMAP", input.Settings.IMAPPort}, {"SMTP", input.Settings.SMTPPort}} {
		if port.value < 1 || port.value > 65535 {
			return input, fmt.Errorf("%s 端口须在 1–65535 之间", port.label)
		}
	}
	if input.Settings.IMAPSecurity == "" {
		input.Settings.IMAPSecurity = mail.SecurityTLS
	}
	if input.Settings.SMTPSecurity == "" {
		input.Settings.SMTPSecurity = mail.SecurityTLS
	}
	for _, sec := range []struct {
		label string
		value mail.Security
	}{{"IMAP", input.Settings.IMAPSecurity}, {"SMTP", input.Settings.SMTPSecurity}} {
		if sec.value != mail.SecurityTLS && sec.value != mail.SecurityStartTLS {
			return input, fmt.Errorf("%s 安全模式须为 TLS 或 STARTTLS", sec.label)
		}
	}
	if input.Settings.AuthKind == "" {
		input.Settings.AuthKind = mail.AuthPassword
	}
	switch input.Settings.AuthKind {
	case mail.AuthPassword, mail.AuthAppPassword, mail.AuthOAuth2:
	default:
		return input, fmt.Errorf("未知认证方式 %q", input.Settings.AuthKind)
	}
	if input.Settings.AuthKind != mail.AuthOAuth2 {
		// No stale OAuth identity on a password account.
		input.Settings.OAuthClientID = ""
		input.OAuthClientSecret = ""
	}
	if err := normalizeProxy(&input.Settings); err != nil {
		return input, err
	}
	return input, nil
}

// normalizeProxy validates the per-account proxy choice. Only a
// custom mode carries endpoint fields; inherit/direct clear them so
// a stale endpoint never rides along.
func normalizeProxy(settings *mail.Settings) error {
	settings.ProxyMode = mail.ProxyMode(strings.ToLower(strings.TrimSpace(string(settings.ProxyMode))))
	if settings.ProxyMode == "" {
		settings.ProxyMode = mail.ProxyInherit
	}
	switch settings.ProxyMode {
	case mail.ProxyInherit, mail.ProxyDirect:
		settings.Proxy = mail.Proxy{}
		return nil
	case mail.ProxyCustom:
	default:
		return fmt.Errorf("未知代理模式 %q", settings.ProxyMode)
	}
	p, err := validateProxy(settings.Proxy)
	if err != nil {
		return err
	}
	settings.Proxy = p
	return nil
}

// validateProxy checks one proxy endpoint (scheme/host/port and
// credential shape) and returns it trimmed.
func validateProxy(p mail.Proxy) (mail.Proxy, error) {
	p.Kind = mail.ProxyKind(strings.ToLower(strings.TrimSpace(string(p.Kind))))
	p.Host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(p.Host)), ".")
	p.Username = strings.TrimSpace(p.Username)
	switch p.Kind {
	case mail.ProxySOCKS5, mail.ProxyHTTP:
	case "":
		return p, fmt.Errorf("请选择代理类型（SOCKS5 或 HTTP CONNECT）")
	default:
		return p, fmt.Errorf("未知代理类型 %q（须为 socks5 或 http）", p.Kind)
	}
	if p.Host == "" {
		return p, fmt.Errorf("请填写代理服务器地址")
	}
	if err := validateHost(p.Host); err != nil {
		return p, fmt.Errorf("代理服务器地址不正确：%v（只填主机名或 IP，不要带 scheme）", err)
	}
	if p.Port < 1 || p.Port > 65535 {
		return p, fmt.Errorf("代理端口须在 1–65535 之间")
	}
	if p.Password != "" && p.Username == "" {
		return p, fmt.Errorf("填了代理密码时请同时填写代理用户名")
	}
	if p.Kind == mail.ProxySOCKS5 && (len(p.Username) > 255 || len(p.Password) > 255) {
		return p, fmt.Errorf("代理用户名/密码过长（SOCKS5 上限 255 字节）")
	}
	return p, nil
}

// validateHost rejects schemes, paths, whitespace and host:port
// forms (the port has its own field); bare IPv6 is allowed.
func validateHost(host string) error {
	if host == "" || strings.ContainsAny(host, " \t/\\") ||
		strings.Contains(host, "://") {
		return fmt.Errorf("%q", host)
	}
	if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return fmt.Errorf("%q（端口请填在端口栏）", host)
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") ||
		strings.Contains(host, "..") {
		return fmt.Errorf("%q", host)
	}
	return nil
}

// TestConnection verifies IMAP (login + folders) and SMTP (login) without saving.
func (s *Service) TestConnection(ctx context.Context, input AccountInput) (TestResult, error) {
	input, err := normalize(input)
	if err != nil {
		return TestResult{}, err
	}
	if input.Settings.AuthKind == mail.AuthOAuth2 {
		return TestResult{}, fmt.Errorf("OAuth 账号请用「OAuth 登录并保存」，不能用密码测试")
	}
	if input.Secret == "" {
		return TestResult{}, fmt.Errorf("请填写密码或授权码")
	}
	connSettings, err := s.resolveProxy(input.Settings, 0)
	if err != nil {
		return TestResult{}, err
	}
	folders, err := s.tester.TestIMAP(ctx, connSettings, input.Secret)
	if err != nil {
		return TestResult{}, err
	}
	if err := s.tester.TestSMTP(ctx, connSettings, input.Secret); err != nil {
		return TestResult{}, err
	}
	return TestResult{Folders: folders}, nil
}

// AddAccount tests the connection first and only then saves, so a stored
// account is one that demonstrably logged in.
func (s *Service) AddAccount(ctx context.Context, input AccountInput) (store.Account, TestResult, error) {
	if input.Settings.AuthKind == mail.AuthOAuth2 {
		return store.Account{}, TestResult{},
			fmt.Errorf("OAuth 账号请用「OAuth 登录并保存」添加")
	}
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

// UpdateAccount rewrites an account after re-testing the connection
// with the new settings, so a typo'd host or rotated password is
// caught here instead of bricking background sync. An empty secret
// keeps the stored one. Disabling is the exception: stopping sync
// must always work, even offline, so enabled=false saves untested
// (re-enabling re-tests). OAuth accounts keep their authorization:
// changing client_id/secret or flipping into OAuth requires the
// browser flow, and flipping out to password clears OAuth state.
func (s *Service) UpdateAccount(ctx context.Context, id int64, input AccountInput, enabled bool) (store.Account, error) {
	existing, err := s.store.GetAccount(id)
	if err != nil {
		return store.Account{}, err
	}
	normalized, err := normalize(input)
	if err != nil {
		return store.Account{}, err
	}
	settings := normalized.Settings
	if settings.AuthKind == mail.AuthOAuth2 {
		if existing.Settings.AuthKind != mail.AuthOAuth2 {
			return store.Account{}, fmt.Errorf("该账号不是 OAuth 登录；改用 OAuth 请删除后重新添加，或在账号管理里重新授权")
		}
		if settings.OAuthClientID == "" {
			settings.OAuthClientID = existing.Settings.OAuthClientID
		}
		if settings.OAuthClientID != existing.Settings.OAuthClientID ||
			normalized.OAuthClientSecret != "" {
			return store.Account{}, fmt.Errorf("更换 OAuth client_id/client_secret 需重新授权，请在账号管理里点「重新授权」")
		}
		if settings.ProviderKind != existing.Settings.ProviderKind {
			return store.Account{}, fmt.Errorf("OAuth 账号不能更换服务商类型")
		}
	} else if normalized.Secret == "" && existing.Settings.AuthKind == mail.AuthOAuth2 {
		return store.Account{}, fmt.Errorf("改用密码登录请填写密码或授权码")
	}

	if enabled {
		var secret string
		if settings.AuthKind == mail.AuthOAuth2 {
			// Test with a live access token (refreshing if needed);
			// a dead refresh surfaces as NeedsReauth, not a save.
			secret, err = s.credential(ctx, id)
			if err != nil {
				return store.Account{}, err
			}
		} else if normalized.Secret != "" {
			secret = normalized.Secret
		} else {
			secret, err = s.store.Secret(id)
			if err != nil {
				return store.Account{}, err
			}
		}
		connSettings, err := s.resolveProxy(settings, id)
		if err != nil {
			return store.Account{}, err
		}
		if _, err := s.tester.TestIMAP(ctx, connSettings, secret); err != nil {
			return store.Account{}, err
		}
		if err := s.tester.TestSMTP(ctx, connSettings, secret); err != nil {
			return store.Account{}, err
		}
	}

	account, err := s.store.UpdateAccountOAuth(id, settings,
		normalized.Secret, normalized.OAuthClientSecret, enabled)
	if err != nil {
		return store.Account{}, err
	}
	if settings.AuthKind != mail.AuthOAuth2 {
		s.clearToken(id)
	}
	if !enabled {
		s.stopWorker(id)
	}
	// Serialize the status/worker flip with any in-flight sync so
	// a finishing round cannot overwrite the disabled state (or
	// vice versa).
	unlock := s.syncLocks.lock(id)
	if !enabled {
		s.setStatus(id, SyncStatus{State: SyncNever})
	} else {
		s.ensureWorker(id)
		s.kickWorker(id)
	}
	unlock()
	return account, nil
}

// DeleteAccount removes an account, its stored credential, its FTS
// entries (store-side) and its attachment files. Content-addressed
// files another account or draft still references are kept.
func (s *Service) DeleteAccount(ctx context.Context, id int64) error {
	s.stopWorker(id)
	// Wait out any in-flight sync round (its context is cancelled
	// above when it was the worker's) so it cannot write into the
	// account being deleted or resurrect its status afterwards.
	unlock := s.syncLocks.lock(id)
	defer unlock()
	candidates, _ := s.store.AccountAttachmentPaths(id)
	if err := s.store.DeleteAccount(id); err != nil {
		return err
	}
	s.pruneAttachmentFiles(candidates)
	s.clearToken(id)
	s.mu.Lock()
	delete(s.statuses, id)
	s.mu.Unlock()
	s.log.Info("Account deleted", map[string]any{"id": id})
	return nil
}
