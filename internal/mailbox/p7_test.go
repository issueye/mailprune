package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/secretbox"
	"github.com/learningdog1/mailprune/internal/store"
)

// TestNormalizeStrict: malformed inputs fail with clear errors;
// trims/lowercasing apply; explicit STARTTLS survives.
func TestNormalizeStrict(t *testing.T) {
	base := func() AccountInput {
		return AccountInput{Settings: mail.Settings{
			Email: " User@Example.COM ", ProviderKind: "manual",
			IMAPHost: " IMAP.Example.com. ", IMAPPort: 143, IMAPSecurity: " STARTTLS ",
			SMTPHost: "SMTP.Example.com", SMTPPort: 587, SMTPSecurity: mail.SecurityStartTLS,
			AuthKind: "password",
		}, Secret: "  auth-code  "}
	}
	got, err := normalize(base())
	if err != nil {
		t.Fatalf("normalize valid: %v", err)
	}
	if got.Settings.Email != "user@example.com" ||
		got.Settings.IMAPHost != "imap.example.com" ||
		got.Settings.IMAPSecurity != mail.SecurityStartTLS ||
		got.Secret != "auth-code" {
		t.Fatalf("normalized = %+v secret %q", got.Settings, got.Secret)
	}
	bad := []struct {
		name   string
		mutate func(*AccountInput)
	}{
		{"email no at", func(in *AccountInput) { in.Settings.Email = "userexample.com" }},
		{"email spaces", func(in *AccountInput) { in.Settings.Email = "u ser@example.com" }},
		{"email empty domain", func(in *AccountInput) { in.Settings.Email = "user@" }},
		{"port too big", func(in *AccountInput) { in.Settings.IMAPPort = 70000 }},
		{"port negative", func(in *AccountInput) { in.Settings.SMTPPort = -1 }},
		{"host with scheme", func(in *AccountInput) { in.Settings.IMAPHost = "imaps://imap.example.com" }},
		{"host with port", func(in *AccountInput) { in.Settings.SMTPHost = "smtp.example.com:587" }},
		{"security plain", func(in *AccountInput) { in.Settings.IMAPSecurity = "plain" }},
		{"auth unknown", func(in *AccountInput) { in.Settings.AuthKind = "kerberos" }},
		{"provider unknown", func(in *AccountInput) { in.Settings.ProviderKind = "aol" }},
	}
	for _, tc := range bad {
		in := base()
		tc.mutate(&in)
		if _, err := normalize(in); err == nil {
			t.Errorf("%s: normalize succeeded, want error", tc.name)
		}
	}
	// Non-OAuth accounts carry no OAuth identity.
	in := base()
	in.Settings.OAuthClientID = "stale"
	in.OAuthClientSecret = "stale"
	got, err = normalize(in)
	if err != nil || got.Settings.OAuthClientID != "" || got.OAuthClientSecret != "" {
		t.Fatalf("stale oauth fields kept: %+v %q %v", got.Settings, got.OAuthClientSecret, err)
	}
}

// TestAddAccountOAuthAndDuplicateGuards: AddAccount refuses OAuth
// kind (no bricked account), duplicate emails are case-insensitive.
func TestAddAccountOAuthAndDuplicateGuards(t *testing.T) {
	svc := newService(t, &fakeTester{})
	ctx := context.Background()
	if _, _, err := svc.AddAccount(ctx, AccountInput{Settings: mail.Settings{
		Email: "user@gmail.com", ProviderKind: "gmail", AuthKind: mail.AuthOAuth2,
	}, Secret: "x"}); err == nil || !strings.Contains(err.Error(), "OAuth") {
		t.Fatalf("AddAccount oauth err = %v", err)
	}
	input := AccountInput{Settings: mail.Settings{
		Email: "User@Example.com", ProviderKind: "manual",
		IMAPHost: "imap.example.com", SMTPHost: "smtp.example.com",
	}, Secret: "secret"}
	if _, _, err := svc.AddAccount(ctx, input); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	input.Settings.Email = "user@example.COM"
	if _, _, err := svc.AddAccount(ctx, input); err == nil {
		t.Fatal("case-insensitive duplicate accepted")
	}
}

// TestUpdateAccountRetestsAndFlips: update re-tests before saving,
// disabling saves untested, auth flips do not brick.
func TestUpdateAccountRetestsAndFlips(t *testing.T) {
	tester := &fakeTester{}
	svc := newService(t, tester)
	ctx := context.Background()
	account, _, err := svc.AddAccount(ctx, AccountInput{Settings: mail.Settings{
		Email: "user@example.com", ProviderKind: "manual",
		IMAPHost: "imap.example.com", SMTPHost: "smtp.example.com",
	}, Secret: "secret-1"})
	if err != nil {
		t.Fatal(err)
	}
	// Broken new host: re-test fails, stored account unchanged.
	tester.imapErr = errors.New("IMAP 登录失败")
	broken := AccountInput{Settings: account.Settings}
	broken.Settings.IMAPHost = "imap.wrong.example"
	if _, err := svc.UpdateAccount(ctx, account.ID, broken, true); err == nil {
		t.Fatal("UpdateAccount with failing test saved")
	}
	stored, _ := svc.store.GetAccount(account.ID)
	if stored.Settings.IMAPHost != "imap.example.com" {
		t.Fatalf("host changed despite failed test: %+v", stored.Settings)
	}
	// Disabling always works, even while the server is broken.
	if _, err := svc.UpdateAccount(ctx, account.ID, broken, false); err != nil {
		t.Fatalf("disable untested: %v", err)
	}
	stored, _ = svc.store.GetAccount(account.ID)
	if stored.Enabled {
		t.Fatal("account still enabled")
	}
	// Re-enabling re-tests (and fails while broken).
	if _, err := svc.UpdateAccount(ctx, account.ID,
		AccountInput{Settings: stored.Settings}, true); err == nil {
		t.Fatal("re-enable with failing test saved")
	}
	tester.imapErr = nil
	// Flip to OAuth via update is refused (needs browser flow).
	flip := AccountInput{Settings: stored.Settings}
	flip.Settings.AuthKind = mail.AuthOAuth2
	flip.Settings.OAuthClientID = "client-1"
	if _, err := svc.UpdateAccount(ctx, account.ID, flip, true); err == nil {
		t.Fatal("password->oauth flip via update accepted")
	}
	if _, err := svc.UpdateAccount(ctx, account.ID,
		AccountInput{Settings: stored.Settings}, true); err != nil {
		t.Fatalf("re-enable after fix: %v", err)
	}
}

// countingSyncer records sync/watch calls for worker tests.
type countingSyncer struct {
	mu        sync.Mutex
	syncs     int
	watches   int
	syncErr   error
	failFirst int
	watchErr  error
	result    mail.SyncResult
}

func (c *countingSyncer) Sync(ctx context.Context, s mail.Settings, secret string,
	cursors map[string]mail.FolderCursor) (mail.SyncResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncs++
	if c.failFirst > 0 {
		c.failFirst--
		return mail.SyncResult{}, errors.New("同步失败（注入）")
	}
	if c.syncErr != nil {
		return mail.SyncResult{}, c.syncErr
	}
	return c.result, nil
}

func (c *countingSyncer) Watch(ctx context.Context, s mail.Settings, secret string, notify func()) error {
	c.mu.Lock()
	c.watches++
	err := c.watchErr
	c.mu.Unlock()
	if err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func (c *countingSyncer) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.syncs, c.watches
}

func workerService(t *testing.T, syncer provider.Syncer) (*Service, store.Account) {
	t.Helper()
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	account, err := st.CreateAccount(mail.Settings{
		Email: "user@example.com", ProviderKind: "manual",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthPassword,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, &fakeTester{}, syncer, logging.Discard())
	svc.PollInterval = 60 * time.Millisecond
	svc.WorkerBackoff = 30 * time.Millisecond
	t.Cleanup(svc.Stop)
	return svc, account
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestWorkerRecoversAfterFailures: sync failures back off inside
// the same worker; once the server recovers, background sync
// resumes without restart and the worker mark stays put.
func TestWorkerRecoversAfterFailures(t *testing.T) {
	syncer := &countingSyncer{failFirst: 3, result: inboxSync(nil)}
	svc, account := workerService(t, syncer)
	svc.Start(context.Background())
	waitFor(t, "worker to recover and sync ok", func() bool {
		return svc.statusOf(account.ID).State == SyncOK
	})
	syncs, _ := syncer.counts()
	if syncs < 4 {
		t.Fatalf("syncs = %d, want failures + recovery", syncs)
	}
	svc.mu.Lock()
	running := svc.workers[account.ID] != nil
	svc.mu.Unlock()
	if !running {
		t.Fatal("worker mark cleared after failures")
	}
}

// TestWorkerIdleUnsupportedPollsNotBusyLoops: without IDLE the
// worker waits a poll interval between rounds.
func TestWorkerIdleUnsupportedPollsNotBusyLoops(t *testing.T) {
	syncer := &countingSyncer{result: inboxSync(nil), watchErr: provider.ErrIdleUnsupported}
	svc, account := workerService(t, syncer)
	svc.PollInterval = 80 * time.Millisecond
	svc.Start(context.Background())
	time.Sleep(420 * time.Millisecond)
	svc.Stop()
	syncs, watches := syncer.counts()
	// ~5 rounds in 420ms at 80ms poll; a busy loop would be hundreds.
	if syncs < 2 || syncs > 12 {
		t.Fatalf("syncs = %d watches = %d, want polling cadence", syncs, watches)
	}
	_ = account
}

// TestDisableStopsWorker: Enabled=false stops the running worker;
// re-enabling starts it again.
func TestDisableStopsWorker(t *testing.T) {
	syncer := &countingSyncer{result: inboxSync(nil)}
	svc, account := workerService(t, syncer)
	svc.Start(context.Background())
	waitFor(t, "first sync", func() bool {
		syncs, _ := syncer.counts()
		return syncs >= 1
	})
	ctx := context.Background()
	if _, err := svc.UpdateAccount(ctx, account.ID,
		AccountInput{Settings: account.Settings}, false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	svc.mu.Lock()
	running := svc.workers[account.ID] != nil
	svc.mu.Unlock()
	if running {
		t.Fatal("worker still marked running after disable")
	}
	before, _ := syncer.counts()
	time.Sleep(250 * time.Millisecond)
	after, _ := syncer.counts()
	if after != before {
		t.Fatalf("syncs continued after disable: %d -> %d", before, after)
	}
	if _, err := svc.UpdateAccount(ctx, account.ID,
		AccountInput{Settings: account.Settings}, true); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	waitFor(t, "sync after re-enable", func() bool {
		syncs, _ := syncer.counts()
		return syncs > after
	})
}

// oauthModeHarness is a token endpoint with switchable failure mode
// and refresh delay, for singleflight / classification tests.
type oauthModeHarness struct {
	flow      *provider.OAuthFlow
	refreshes atomic.Int32
	mode      atomic.Int32 // 0 ok, 1 invalid_grant, 2 http 500
	delay     time.Duration
}

func newOAuthModeHarness(t *testing.T, delay time.Duration) *oauthModeHarness {
	t.Helper()
	h := &oauthModeHarness{delay: delay}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "access-1", "refresh_token": "refresh-1", "expires_in": 3600})
		case "refresh_token":
			n := h.refreshes.Add(1)
			if h.delay > 0 {
				time.Sleep(h.delay)
			}
			switch h.mode.Load() {
			case 1:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"revoked"}`))
			case 2:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"server_error"}`))
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  fmt.Sprintf("access-r%d", n),
					"refresh_token": fmt.Sprintf("refresh-r%d", n),
					"expires_in":    3600})
			}
		}
	}))
	t.Cleanup(server.Close)
	h.flow = &provider.OAuthFlow{
		Config: &provider.OAuthConfig{
			AuthURL: server.URL + "/authorize", TokenURL: server.URL + "/token",
			Scopes: []string{"mail"}, ClientSecretRequired: true,
		},
		OpenBrowser: func(u string) error {
			parsed, _ := url.Parse(u)
			q := parsed.Query()
			go func() {
				resp, err := http.Get(q.Get("redirect_uri") + "?code=c&state=" + q.Get("state"))
				if err == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
		Timeout: 5 * time.Second,
	}
	return h
}

func addOAuthForTest(t *testing.T, svc *Service, h *oauthModeHarness) store.Account {
	t.Helper()
	svc.OAuth = h.flow
	account, _, err := svc.AddOAuthAccount(context.Background(), AccountInput{
		Settings: mail.Settings{Email: "user@gmail.com", ProviderKind: "gmail"},
	}, "client-123", "secret-123")
	if err != nil {
		t.Fatalf("AddOAuthAccount: %v", err)
	}
	// Client secret persisted (encrypted) and retrievable for refresh.
	if secret, err := svc.store.OAuthClientSecret(account.ID); err != nil || secret != "secret-123" {
		t.Fatalf("stored client secret = %q, %v", secret, err)
	}
	return account
}

// TestCredentialSingleflightAndClassification: concurrent refreshes
// share one token request; 5xx is a plain failure, invalid_grant
// is NeedsReauth.
func TestCredentialSingleflightAndClassification(t *testing.T) {
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	h := newOAuthModeHarness(t, 150*time.Millisecond)
	svc := New(st, &fakeTester{}, &secretRecordingSyncer{result: inboxSync(nil)}, logging.Discard())
	account := addOAuthForTest(t, svc, h)
	ctx := context.Background()

	svc.clearToken(account.ID)
	var wg sync.WaitGroup
	tokens := make([]string, 8)
	for i := range tokens {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tokens[i], _ = svc.credential(ctx, account.ID)
		}(i)
	}
	wg.Wait()
	if got := h.refreshes.Load(); got != 1 {
		t.Fatalf("refresh requests = %d, want singleflight 1", got)
	}
	for _, token := range tokens {
		if token != tokens[0] || token == "" {
			t.Fatalf("tokens diverged: %v", tokens)
		}
	}

	// 5xx: ordinary failure, no NeedsReauth.
	h.mode.Store(2)
	svc.clearToken(account.ID)
	if _, err := svc.credential(ctx, account.ID); err == nil || errors.Is(err, ErrNeedsReauth) {
		t.Fatalf("5xx credential err = %v, want plain failure", err)
	}
	if status := svc.statusOf(account.ID); status.NeedsReauth || status.State != SyncFailed {
		t.Fatalf("5xx status = %+v, want failed without NeedsReauth", status)
	}

	// invalid_grant: NeedsReauth.
	h.mode.Store(1)
	svc.clearToken(account.ID)
	if _, err := svc.credential(ctx, account.ID); !errors.Is(err, ErrNeedsReauth) {
		t.Fatalf("invalid_grant err = %v, want ErrNeedsReauth", err)
	}
	if status := svc.statusOf(account.ID); !status.NeedsReauth {
		t.Fatalf("invalid_grant status = %+v, want NeedsReauth", status)
	}
}

// authFailOnceSyncer rejects the first secret as revoked, then works.
type authFailOnceSyncer struct {
	mu      sync.Mutex
	secrets []string
	result  mail.SyncResult
}

func (s *authFailOnceSyncer) Sync(ctx context.Context, settings mail.Settings,
	secret string, cursors map[string]mail.FolderCursor) (mail.SyncResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secrets = append(s.secrets, secret)
	if len(s.secrets) == 1 {
		return mail.SyncResult{}, fmt.Errorf("IMAP 登录失败（%w）: revoked", provider.ErrAuthFailed)
	}
	return s.result, nil
}

func (s *authFailOnceSyncer) Watch(ctx context.Context, settings mail.Settings,
	secret string, notify func()) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestRevokedAccessTokenRefreshesAndRetries: a server-side revoked
// access token clears the cache, refreshes, and the sync retries
// once with the fresh token instead of failing until expiry.
func TestRevokedAccessTokenRefreshesAndRetries(t *testing.T) {
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	h := newOAuthModeHarness(t, 0)
	syncer := &authFailOnceSyncer{result: inboxSync(nil)}
	svc := New(st, &fakeTester{}, syncer, logging.Discard())
	account := addOAuthForTest(t, svc, h)

	if err := svc.SyncAccount(context.Background(), account.ID); err != nil {
		t.Fatalf("SyncAccount after revoked token: %v", err)
	}
	if len(syncer.secrets) != 2 || syncer.secrets[0] != "access-1" ||
		syncer.secrets[1] == "access-1" || syncer.secrets[1] == "" {
		t.Fatalf("secrets = %v, want [access-1 fresh]", syncer.secrets)
	}
	if status := svc.statusOf(account.ID); status.State != SyncOK || status.NeedsReauth {
		t.Fatalf("status = %+v, want ok", status)
	}
}

// TestWorkerCredentialFailureThenReauthRecovers: an OAuth worker
// whose refresh token dies keeps retrying in backoff; after
// re-authorization background sync resumes.
func TestWorkerCredentialFailureThenReauthRecovers(t *testing.T) {
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	h := newOAuthModeHarness(t, 0)
	syncer := &countingSyncer{result: inboxSync(nil)}
	svc := New(st, &fakeTester{}, syncer, logging.Discard())
	svc.PollInterval = 60 * time.Millisecond
	svc.WorkerBackoff = 30 * time.Millisecond
	t.Cleanup(svc.Stop)
	account := addOAuthForTest(t, svc, h)

	h.mode.Store(1) // refresh token dead
	svc.clearToken(account.ID)
	svc.Start(context.Background())
	waitFor(t, "NeedsReauth status", func() bool {
		return svc.statusOf(account.ID).NeedsReauth
	})
	svc.mu.Lock()
	running := svc.workers[account.ID] != nil
	svc.mu.Unlock()
	if !running {
		t.Fatal("worker exited on credential failure")
	}

	h.mode.Store(0)
	if err := svc.ReauthorizeOAuth(context.Background(), account.ID, "", ""); err != nil {
		t.Fatalf("ReauthorizeOAuth: %v", err)
	}
	waitFor(t, "sync ok after reauth", func() bool {
		return svc.statusOf(account.ID).State == SyncOK
	})
}
