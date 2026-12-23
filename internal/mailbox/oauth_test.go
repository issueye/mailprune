package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/secretbox"
	"github.com/learningdog1/mailprune/internal/store"
)

// oauthHarness is a fake token endpoint + browser that completes the
// loopback callback, counting refreshes.
type oauthHarness struct {
	flow      *provider.OAuthFlow
	refreshes int
	dead      bool
}

func newOAuthHarness(t *testing.T) *oauthHarness {
	t.Helper()
	h := &oauthHarness{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "access-1", "refresh_token": "refresh-1", "expires_in": 3600})
		case "refresh_token":
			h.refreshes++
			if h.dead {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"revoked"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "access-2", "refresh_token": "refresh-2", "expires_in": 3600})
		}
	}))
	t.Cleanup(server.Close)
	h.flow = &provider.OAuthFlow{
		Config: &provider.OAuthConfig{
			AuthURL: server.URL + "/authorize", TokenURL: server.URL + "/token",
			Scopes: []string{"mail"},
		},
		OpenBrowser: func(u string) error {
			parsed, err := url.Parse(u)
			if err != nil {
				return err
			}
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

type secretRecordingSyncer struct {
	secrets []string
	result  mail.SyncResult
}

func (s *secretRecordingSyncer) Sync(ctx context.Context, settings mail.Settings,
	secret string, cursors map[string]mail.FolderCursor) (mail.SyncResult, error) {
	s.secrets = append(s.secrets, secret)
	return s.result, nil
}

func (s *secretRecordingSyncer) Watch(ctx context.Context, settings mail.Settings,
	secret string, notify func()) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestAddOAuthAccountAndTokenLifecycle: browser flow → test → save
// (refresh encrypted, mask says OAuth) → sync presents the access
// token → expiry refreshes once and persists rotation → dead refresh
// surfaces NeedsReauth → reauthorize recovers.
func TestAddOAuthAccountAndTokenLifecycle(t *testing.T) {
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	harness := newOAuthHarness(t)
	syncer := &secretRecordingSyncer{result: inboxSync(nil)}
	svc := New(st, &fakeTester{}, syncer, logging.Discard())
	svc.OAuth = harness.flow
	ctx := context.Background()

	account, _, err := svc.AddOAuthAccount(ctx, AccountInput{Settings: mail.Settings{
		Email: "user@gmail.com", ProviderKind: "gmail",
	}}, "client-123", "secret-123")
	if err != nil {
		t.Fatalf("AddOAuthAccount: %v", err)
	}
	if account.Settings.AuthKind != mail.AuthOAuth2 ||
		account.Settings.OAuthClientID != "client-123" ||
		account.SecretMask != "OAuth" {
		t.Fatalf("account = %+v", account)
	}
	if refresh, err := st.OAuthRefresh(account.ID); err != nil || refresh != "refresh-1" {
		t.Fatalf("stored refresh = %q, %v", refresh, err)
	}

	// Sync uses the cached access token, no refresh yet.
	if err := svc.SyncAccount(ctx, account.ID); err != nil {
		t.Fatalf("SyncAccount: %v", err)
	}
	if len(syncer.secrets) != 1 || syncer.secrets[0] != "access-1" || harness.refreshes != 0 {
		t.Fatalf("secrets = %v refreshes = %d", syncer.secrets, harness.refreshes)
	}

	// Expire the cache: next sync refreshes once, rotation persisted.
	svc.mu.Lock()
	svc.tokens[account.ID] = tokenCacheEntry{access: "access-1", expiresAt: time.Now()}
	svc.mu.Unlock()
	if err := svc.SyncAccount(ctx, account.ID); err != nil {
		t.Fatalf("SyncAccount after expiry: %v", err)
	}
	if syncer.secrets[1] != "access-2" || harness.refreshes != 1 {
		t.Fatalf("secrets = %v refreshes = %d", syncer.secrets, harness.refreshes)
	}
	if refresh, _ := st.OAuthRefresh(account.ID); refresh != "refresh-2" {
		t.Fatalf("rotated refresh not persisted: %q", refresh)
	}

	// Dead refresh token: honest NeedsReauth, no silent fallback.
	harness.dead = true
	svc.mu.Lock()
	svc.tokens[account.ID] = tokenCacheEntry{access: "access-2", expiresAt: time.Now()}
	svc.mu.Unlock()
	if err := svc.SyncAccount(ctx, account.ID); !errors.Is(err, ErrNeedsReauth) {
		t.Fatalf("SyncAccount dead refresh err = %v, want ErrNeedsReauth", err)
	}
	if status := svc.statusOf(account.ID); !status.NeedsReauth || status.State != SyncFailed {
		t.Fatalf("status = %+v, want failed+NeedsReauth", status)
	}

	// Reauthorize recovers with a fresh refresh token.
	harness.dead = false
	if err := svc.ReauthorizeOAuth(ctx, account.ID, "", ""); err != nil {
		t.Fatalf("ReauthorizeOAuth: %v", err)
	}
	if refresh, _ := st.OAuthRefresh(account.ID); refresh != "refresh-1" {
		t.Fatalf("refresh after reauth = %q", refresh)
	}
	if err := svc.SyncAccount(ctx, account.ID); err != nil {
		t.Fatalf("SyncAccount after reauth: %v", err)
	}
}

// TestNewMailNotificationRules: first full sync never notifies, new
// unseen inbox mail does, seen-only and disabled do not, quiet hours
// mark Quiet.
func TestNewMailNotificationRules(t *testing.T) {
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
	msg := func(uid uint32, seen bool) mail.Message {
		return mail.Message{UID: uid, Subject: "Hi", FromName: "Alice",
			FromAddr: "alice@example.com", Seen: seen, DateUnixMilli: 1000}
	}
	syncer := &fakeSyncer{results: []mail.SyncResult{
		inboxSync([]mail.FlagState{{UID: 1}}, msg(1, false)), // first full sync
		inboxSync([]mail.FlagState{{UID: 1}, {UID: 2}}, msg(2, false)),
		inboxSync([]mail.FlagState{{UID: 1}, {UID: 2}, {UID: 3, Seen: true}}, msg(3, true)),
		inboxSync([]mail.FlagState{{UID: 1}, {UID: 2}, {UID: 3, Seen: true}, {UID: 4}}, msg(4, false)),
	}}
	svc := New(st, &fakeTester{}, syncer, logging.Discard())
	if !svc.NotifyPrefs.QuietHours || svc.NotifyPrefs.QuietStart != 22 ||
		svc.NotifyPrefs.QuietEnd != 8 {
		t.Fatalf("quiet hours default = %+v, want on 22→8", svc.NotifyPrefs)
	}
	svc.NotifyPrefs.QuietHours = false // loud path under test
	var notes []Notification
	svc.OnNotify = func(n Notification) { notes = append(notes, n) }
	ctx := context.Background()

	if err := svc.SyncAccount(ctx, account.ID); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Fatalf("first sync notified: %+v", notes)
	}
	if err := svc.SyncAccount(ctx, account.ID); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].Count != 1 || notes[0].Quiet {
		t.Fatalf("notes = %+v, want one loud notification", notes)
	}
	if err := svc.SyncAccount(ctx, account.ID); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 {
		t.Fatalf("seen-only mail notified: %+v", notes)
	}
	// Disabled switch: no notification.
	svc.NotifyPrefs.Enabled = false
	if err := svc.SyncAccount(ctx, account.ID); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 {
		t.Fatalf("disabled notifications fired: %+v", notes)
	}

	// Quiet-hours math, wrapping midnight.
	if !inQuietHours(23, 22, 8) || !inQuietHours(3, 22, 8) ||
		inQuietHours(12, 22, 8) || inQuietHours(8, 22, 8) ||
		!inQuietHours(13, 12, 14) || inQuietHours(14, 12, 14) {
		t.Fatal("inQuietHours mismatch")
	}
}
