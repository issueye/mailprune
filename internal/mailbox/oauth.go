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

// tokenCall is one in-flight refresh shared by concurrent callers
// (singleflight per account): providers that rotate refresh tokens
// invalidate the previous one, so parallel refreshes would race and
// strand the account with a dead stored token.
type tokenCall struct {
	done  chan struct{}
	token string
	err   error
}

func (s *Service) cachedToken(accountID int64) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.tokens[accountID]
	if ok && time.Until(entry.expiresAt) > time.Minute {
		return entry.access, true
	}
	return "", false
}

func (s *Service) cacheToken(accountID int64, access string, expiresAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens == nil {
		s.tokens = map[int64]tokenCacheEntry{}
	}
	s.tokens[accountID] = tokenCacheEntry{access: access, expiresAt: expiresAt}
}

// clearToken drops the cached access token (revoked server-side, or
// the account's auth changed), forcing the next credential() to
// refresh.
func (s *Service) clearToken(accountID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, accountID)
}

// credential resolves what the protocol layer should present: the
// password/app-password, or a fresh OAuth2 access token. Every
// connection path goes through here so token refresh happens once
// (singleflight per account). Only a dead refresh token
// (invalid_grant, missing token/secret) marks NeedsReauth; network
// and 5xx failures are ordinary sync failures that retry.
func (s *Service) credential(ctx context.Context, accountID int64) (string, error) {
	account, err := s.store.GetAccount(accountID)
	if err != nil {
		return "", err
	}
	if account.Settings.AuthKind != mail.AuthOAuth2 {
		secret, err := s.store.Secret(accountID)
		if err != nil && errors.Is(err, store.ErrDecrypt) {
			s.markDecryptFailed(accountID, err)
		}
		return secret, err
	}
	if access, ok := s.cachedToken(accountID); ok {
		return access, nil
	}

	s.mu.Lock()
	if s.tokenCalls == nil {
		s.tokenCalls = map[int64]*tokenCall{}
	}
	if call, ok := s.tokenCalls[accountID]; ok {
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.token, call.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	call := &tokenCall{done: make(chan struct{})}
	s.tokenCalls[accountID] = call
	s.mu.Unlock()

	// The leader refreshes on a detached, bounded context: one
	// caller's cancellation must not fail every waiter, and the
	// provider's token timeout bounds the wait.
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 40*time.Second)
	call.token, call.err = s.refreshToken(refreshCtx, account)
	cancel()

	s.mu.Lock()
	delete(s.tokenCalls, accountID)
	s.mu.Unlock()
	close(call.done)
	return call.token, call.err
}

func (s *Service) refreshToken(ctx context.Context, account store.Account) (string, error) {
	accountID := account.ID
	if access, ok := s.cachedToken(accountID); ok {
		return access, nil
	}
	refresh, err := s.store.OAuthRefresh(accountID)
	if err != nil {
		if errors.Is(err, store.ErrDecrypt) {
			// Key mismatch is not an authorization problem:
			// re-authorizing would encrypt the new token under
			// the wrong key too. Surface it as-is.
			s.markDecryptFailed(accountID, err)
			return "", err
		}
		s.markNeedsReauth(accountID)
		return "", fmt.Errorf("%w（%v）", ErrNeedsReauth, err)
	}
	clientSecret, err := s.store.OAuthClientSecret(accountID)
	if err != nil {
		if errors.Is(err, store.ErrDecrypt) {
			s.markDecryptFailed(accountID, err)
			return "", err
		}
		s.markNeedsReauth(accountID)
		return "", fmt.Errorf("%w（%v）", ErrNeedsReauth, err)
	}
	connSettings, err := s.resolveProxy(account.Settings, accountID)
	if err != nil {
		return "", err
	}
	tokens, err := s.oauthFlowFor(connSettings.Proxy).Refresh(ctx, account.Settings.ProviderKind,
		provider.OAuthCredentials{
			ClientID:     account.Settings.OAuthClientID,
			ClientSecret: clientSecret,
		}, refresh)
	if err != nil {
		if provider.IsInvalidGrant(err) || errors.Is(err, provider.ErrClientSecretRequired) {
			s.markNeedsReauth(accountID)
			return "", fmt.Errorf("%w（%v）", ErrNeedsReauth, err)
		}
		// Network / 5xx / timeout: an ordinary failure. The stored
		// refresh token may be perfectly fine; do not demand
		// re-authorization for a transient outage.
		prev := s.statusOf(accountID)
		s.setStatus(accountID, SyncStatus{
			State: SyncFailed, LastSyncAt: prev.LastSyncAt,
			Err: "OAuth token 刷新失败：" + err.Error(),
		})
		return "", fmt.Errorf("OAuth token 刷新失败: %w", err)
	}
	if tokens.RefreshToken != "" && tokens.RefreshToken != refresh {
		// Provider rotated the refresh token; persist before use.
		if err := s.store.SetOAuthRefresh(accountID, "", "", tokens.RefreshToken); err != nil {
			s.log.Warn("OAuth refresh token rotation not persisted",
				map[string]any{"email": account.Settings.Email, "error": err.Error()})
		}
	}
	s.cacheToken(accountID, tokens.AccessToken, tokens.ExpiresAt)
	return tokens.AccessToken, nil
}

// markDecryptFailed stamps the account status with the decrypt
// failure so the UI shows it instead of a generic sync error.
func (s *Service) markDecryptFailed(accountID int64, err error) {
	prev := s.statusOf(accountID)
	s.setStatus(accountID, SyncStatus{
		State: SyncFailed, LastSyncAt: prev.LastSyncAt, Err: err.Error(),
	})
}

func (s *Service) markNeedsReauth(accountID int64) {
	prev := s.statusOf(accountID)
	s.setStatus(accountID, SyncStatus{
		State: SyncFailed, LastSyncAt: prev.LastSyncAt,
		Err: ErrNeedsReauth.Error(), NeedsReauth: true,
	})
}

// handleAuthFailure reacts to an IMAP/SMTP authentication rejection
// on an OAuth account: the access token was likely revoked
// server-side before its expiry, so drop the cache and refresh now
// (which marks NeedsReauth if the refresh token is dead too). It
// reports whether a fresh token is ready for one retry.
func (s *Service) handleAuthFailure(ctx context.Context, accountID int64, err error) bool {
	if !provider.IsAuthError(err) {
		return false
	}
	account, getErr := s.store.GetAccount(accountID)
	if getErr != nil || account.Settings.AuthKind != mail.AuthOAuth2 {
		return false
	}
	s.clearToken(accountID)
	_, refreshErr := s.credential(ctx, accountID)
	return refreshErr == nil
}

func (s *Service) oauthFlow() *provider.OAuthFlow {
	if s.OAuth != nil {
		return s.OAuth
	}
	return &provider.OAuthFlow{}
}

// oauthFlowFor returns the flow with the account's effective proxy
// applied to token requests. The shared/injected flow is copied,
// never mutated, so concurrent accounts keep their own routing.
func (s *Service) oauthFlowFor(proxy mail.Proxy) *provider.OAuthFlow {
	flow := *s.oauthFlow()
	flow.Proxy = proxy
	return &flow
}

// OAuthSupported reports whether a preset kind offers OAuth login, for
// the add-account form.
func (s *Service) OAuthSupported(kind string) bool {
	return provider.OAuthSupported(kind)
}

// OAuthClientSecretRequired reports whether the form must collect a
// client_secret for this kind.
func (s *Service) OAuthClientSecretRequired(kind string) bool {
	return provider.OAuthClientSecretRequired(kind)
}

// AddOAuthAccount runs the browser authorization flow, tests IMAP and
// SMTP with the access token, and only then saves the account with
// the refresh token (and client_secret, when the provider requires
// one) encrypted. client_id/client_secret are the user's own
// desktop app credentials; the secret is not actually secret for
// installed apps, but it is stored encrypted like everything else.
func (s *Service) AddOAuthAccount(ctx context.Context, input AccountInput, clientID, clientSecret string) (store.Account, TestResult, error) {
	input.Settings.AuthKind = mail.AuthOAuth2
	if strings.TrimSpace(clientID) != "" {
		input.Settings.OAuthClientID = clientID
	}
	if strings.TrimSpace(clientSecret) != "" {
		input.OAuthClientSecret = clientSecret
	}
	input.Secret = ""
	normalized, err := normalize(input)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	if !provider.OAuthSupported(normalized.Settings.ProviderKind) {
		return store.Account{}, TestResult{},
			fmt.Errorf("该服务商不支持 OAuth 登录")
	}
	if normalized.Settings.OAuthClientID == "" {
		return store.Account{}, TestResult{},
			fmt.Errorf("请填写 OAuth client_id（注册方法见 README）")
	}
	creds := provider.OAuthCredentials{
		ClientID:     normalized.Settings.OAuthClientID,
		ClientSecret: normalized.OAuthClientSecret,
	}
	connSettings, err := s.resolveProxy(normalized.Settings, 0)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	tokens, err := s.oauthFlowFor(connSettings.Proxy).Authorize(ctx, normalized.Settings.ProviderKind,
		creds, normalized.Settings.Email)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	if tokens.RefreshToken == "" {
		return store.Account{}, TestResult{},
			fmt.Errorf("OAuth 未返回 refresh token，请确认应用已启用离线访问后重试")
	}
	folders, err := s.tester.TestIMAP(ctx, connSettings, tokens.AccessToken)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	if err := s.tester.TestSMTP(ctx, connSettings, tokens.AccessToken); err != nil {
		return store.Account{}, TestResult{}, err
	}
	account, err := s.store.CreateOAuthAccount(normalized.Settings,
		tokens.RefreshToken, normalized.OAuthClientSecret)
	if err != nil {
		return store.Account{}, TestResult{}, err
	}
	s.cacheToken(account.ID, tokens.AccessToken, tokens.ExpiresAt)
	s.log.Info("OAuth account added", map[string]any{"email": account.Settings.Email})
	s.ensureWorker(account.ID)
	return account, TestResult{Folders: folders}, nil
}

// ReauthorizeOAuth re-runs the browser flow for an existing OAuth
// account whose refresh token died, replacing the stored token.
// Empty clientID/clientSecret keep the stored ones (the secret must
// be supplied once for accounts created before it was collected).
func (s *Service) ReauthorizeOAuth(ctx context.Context, accountID int64, clientID, clientSecret string) error {
	account, err := s.getConnAccount(accountID)
	if err != nil {
		return err
	}
	if account.Settings.AuthKind != mail.AuthOAuth2 {
		return fmt.Errorf("该账号不是 OAuth 登录")
	}
	if strings.TrimSpace(clientID) == "" {
		clientID = account.Settings.OAuthClientID
	}
	if strings.TrimSpace(clientSecret) == "" {
		stored, err := s.store.OAuthClientSecret(accountID)
		if err != nil {
			return err
		}
		clientSecret = stored
	}
	creds := provider.OAuthCredentials{
		ClientID:     strings.TrimSpace(clientID),
		ClientSecret: strings.TrimSpace(clientSecret),
	}
	tokens, err := s.oauthFlowFor(account.Settings.Proxy).Authorize(ctx, account.Settings.ProviderKind,
		creds, account.Settings.Email)
	if err != nil {
		return err
	}
	if tokens.RefreshToken == "" {
		return fmt.Errorf("OAuth 未返回 refresh token，请确认应用已启用离线访问后重试")
	}
	if _, err := s.tester.TestIMAP(ctx, account.Settings, tokens.AccessToken); err != nil {
		return err
	}
	if err := s.store.SetOAuthRefresh(accountID, creds.ClientID, creds.ClientSecret, tokens.RefreshToken); err != nil {
		return err
	}
	s.cacheToken(accountID, tokens.AccessToken, tokens.ExpiresAt)
	unlock := s.syncLocks.lock(accountID)
	s.setStatus(accountID, SyncStatus{State: SyncNever})
	// The worker may be sitting in credential-failure backoff; wake
	// it (or start it) so background sync recovers immediately.
	s.ensureWorker(accountID)
	s.kickWorker(accountID)
	unlock()
	return nil
}
