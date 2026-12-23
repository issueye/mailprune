package mailbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/store"
)

// ErrNeedsReauth marks an OAuth account whose refresh token no longer
// works; the UI offers re-authorization instead of a raw token error.
var ErrNeedsReauth = errors.New("OAuth 授权已失效，请重新授权")

// tokenCacheEntry is one in-memory access token. Access tokens are
// never persisted; only the refresh token is (encrypted, in store).
type tokenCacheEntry struct {
	access    string
	expiresAt time.Time
}

// credential resolves what the protocol layer should present: the
// password/app-password, or a fresh OAuth2 access token. Every
// connection path goes through here so token refresh happens once.
func (s *Service) credential(ctx context.Context, accountID int64) (string, error) {
	account, err := s.store.GetAccount(accountID)
	if err != nil {
		return "", err
	}
	if account.Settings.AuthKind != mail.AuthOAuth2 {
		return s.store.Secret(accountID)
	}
	s.mu.Lock()
	if entry, ok := s.tokens[accountID]; ok && time.Until(entry.expiresAt) > time.Minute {
		s.mu.Unlock()
		return entry.access, nil
	}
	s.mu.Unlock()

	refresh, err := s.store.OAuthRefresh(accountID)
	if err != nil {
		return "", fmt.Errorf("%w（%v）", ErrNeedsReauth, err)
	}
	flow := s.oauthFlow()
	tokens, err := flow.Refresh(ctx, account.Settings.ProviderKind,
		account.Settings.OAuthClientID, refresh)
	if err != nil {
		s.setStatus(accountID, SyncStatus{
			State: SyncFailed, LastSyncAt: s.statusOf(accountID).LastSyncAt,
			Err: ErrNeedsReauth.Error(), NeedsReauth: true,
		})
		return "", fmt.Errorf("%w（%v）", ErrNeedsReauth, err)
	}
	if tokens.RefreshToken != "" && tokens.RefreshToken != refresh {
		// Provider rotated the refresh token; persist before use.
		if err := s.store.SetOAuthRefresh(accountID, "", tokens.RefreshToken); err != nil {
			s.log.Warn("OAuth refresh token rotation not persisted",
				map[string]any{"email": account.Settings.Email, "error": err.Error()})
		}
	}
	s.mu.Lock()
	if s.tokens == nil {
		s.tokens = map[int64]tokenCacheEntry{}
	}
	s.tokens[accountID] = tokenCacheEntry{access: tokens.AccessToken, expiresAt: tokens.ExpiresAt}
	s.mu.Unlock()
	return tokens.AccessToken, nil
}

func (s *Service) oauthFlow() *provider.OAuthFlow {
	if s.OAuth != nil {
		return s.OAuth
	}
	return &provider.OAuthFlow{}
}

// OAuthSupported reports whether a preset kind offers OAuth login, for
// the add-account form.
func (s *Service) OAuthSupported(kind string) bool {
	return provider.OAuthSupported(kind)
}

// AddOAuthAccount runs the browser authorization flow, tests IMAP and
// SMTP with the access token, and only then saves the account with the
// refresh token encrypted. client_id is the user's own desktop app id.
func (s *Service) AddOAuthAccount(ctx context.Context, input AccountInput, clientID string) (store.Account, TestResult, error) {
	input.Settings.AuthKind = mail.AuthOAuth2
	input.Settings.OAuthClientID = strings.TrimSpace(clientID)
	normalized, err := normalize(input)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	if normalized.Settings.OAuthClientID == "" {
		return store.Account{}, TestResult{},
			fmt.Errorf("请填写 OAuth client_id（注册方法见 README）")
	}
	tokens, err := s.oauthFlow().Authorize(ctx, normalized.Settings.ProviderKind,
		normalized.Settings.OAuthClientID, normalized.Settings.Email)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	if tokens.RefreshToken == "" {
		return store.Account{}, TestResult{},
			fmt.Errorf("OAuth 未返回 refresh token，请确认应用已启用离线访问后重试")
	}
	folders, err := s.tester.TestIMAP(ctx, normalized.Settings, tokens.AccessToken)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	if err := s.tester.TestSMTP(ctx, normalized.Settings, tokens.AccessToken); err != nil {
		return store.Account{}, TestResult{}, err
	}
	account, err := s.store.CreateOAuthAccount(normalized.Settings, tokens.RefreshToken)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	s.mu.Lock()
	if s.tokens == nil {
		s.tokens = map[int64]tokenCacheEntry{}
	}
	s.tokens[account.ID] = tokenCacheEntry{access: tokens.AccessToken, expiresAt: tokens.ExpiresAt}
	s.mu.Unlock()
	s.log.Info("OAuth account added", map[string]any{"email": account.Settings.Email})
	s.ensureWorker(account.ID)
	return account, TestResult{Folders: folders}, nil
}

// ReauthorizeOAuth re-runs the browser flow for an existing OAuth
// account whose refresh token died, replacing the stored token.
func (s *Service) ReauthorizeOAuth(ctx context.Context, accountID int64, clientID string) error {
	account, err := s.store.GetAccount(accountID)
	if err != nil {
		return err
	}
	if account.Settings.AuthKind != mail.AuthOAuth2 {
		return fmt.Errorf("该账号不是 OAuth 登录")
	}
	if strings.TrimSpace(clientID) == "" {
		clientID = account.Settings.OAuthClientID
	}
	tokens, err := s.oauthFlow().Authorize(ctx, account.Settings.ProviderKind,
		clientID, account.Settings.Email)
	if err != nil {
		return err
	}
	if tokens.RefreshToken == "" {
		return fmt.Errorf("OAuth 未返回 refresh token，请确认应用已启用离线访问后重试")
	}
	if _, err := s.tester.TestIMAP(ctx, account.Settings, tokens.AccessToken); err != nil {
		return err
	}
	if err := s.store.SetOAuthRefresh(accountID, clientID, tokens.RefreshToken); err != nil {
		return err
	}
	s.mu.Lock()
	if s.tokens == nil {
		s.tokens = map[int64]tokenCacheEntry{}
	}
	s.tokens[accountID] = tokenCacheEntry{access: tokens.AccessToken, expiresAt: tokens.ExpiresAt}
	s.mu.Unlock()
	s.setStatus(accountID, SyncStatus{State: SyncNever})
	s.ensureWorker(accountID)
	return nil
}
