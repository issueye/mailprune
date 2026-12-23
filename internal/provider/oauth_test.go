package provider

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/fakemail"
	"github.com/learningdog1/mailprune/internal/mail"
)

// fakeTokenServer is an OAuth token endpoint that verifies PKCE on
// code exchange and rotates refresh tokens.
type fakeTokenServer struct {
	*httptest.Server
	challenge string
	refreshes int
}

func newFakeTokenServer(t *testing.T) *fakeTokenServer {
	t.Helper()
	f := &fakeTokenServer{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"pkce mismatch"}`))
				return
			}
			if r.Form.Get("code") != "auth-code-1" || r.Form.Get("client_id") != "client-123" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "access-1", "refresh_token": "refresh-1",
				"expires_in": 3600,
			})
		case "refresh_token":
			f.refreshes++
			if r.Form.Get("refresh_token") == "refresh-dead" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"revoked"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  fmt.Sprintf("access-r%d", f.refreshes),
				"refresh_token": fmt.Sprintf("refresh-r%d", f.refreshes),
				"expires_in":    3600,
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeTokenServer) flow(open func(string) error) *OAuthFlow {
	return &OAuthFlow{
		Config: &OAuthConfig{
			AuthURL:  f.URL + "/authorize",
			TokenURL: f.URL + "/token",
			Scopes:   []string{"mail"},
		},
		OpenBrowser: open,
		Timeout:     5 * time.Second,
	}
}

// TestOAuthAuthorizePKCEAndState drives the loopback flow: the fake
// browser follows the redirect with the right state, and the token
// endpoint verifies the PKCE verifier against the challenge.
func TestOAuthAuthorizePKCEAndState(t *testing.T) {
	token := newFakeTokenServer(t)
	var authURL string
	flow := token.flow(func(u string) error {
		authURL = u
		parsed, err := url.Parse(u)
		if err != nil {
			return err
		}
		q := parsed.Query()
		token.challenge = q.Get("code_challenge")
		if q.Get("code_challenge_method") != "S256" || token.challenge == "" {
			return fmt.Errorf("missing PKCE challenge in %s", u)
		}
		redirect := q.Get("redirect_uri")
		if !strings.HasPrefix(redirect, "http://127.0.0.1:") {
			return fmt.Errorf("redirect_uri = %q, want loopback", redirect)
		}
		go func() {
			resp, err := http.Get(redirect + "?code=auth-code-1&state=" + q.Get("state"))
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	})
	tokens, err := flow.Authorize(context.Background(), "gmail", OAuthCredentials{ClientID: "client-123", ClientSecret: "secret-123"}, "user@example.com")
	if err != nil {
		t.Fatalf("Authorize: %v (url %s)", err, authURL)
	}
	if tokens.AccessToken != "access-1" || tokens.RefreshToken != "refresh-1" {
		t.Fatalf("tokens = %+v", tokens)
	}
	if time.Until(tokens.ExpiresAt) < 59*time.Minute {
		t.Fatalf("expiry = %v", tokens.ExpiresAt)
	}
}

// TestOAuthAuthorizeIgnoresForgedCallback: a local process racing a
// bogus error/code callback (wrong state) at the loopback port must
// not abort or hijack the authorization; the genuine callback that
// follows still completes, and a duplicate callback does not wedge.
func TestOAuthAuthorizeIgnoresForgedCallback(t *testing.T) {
	token := newFakeTokenServer(t)
	flow := token.flow(func(u string) error {
		parsed, _ := url.Parse(u)
		redirect := parsed.Query().Get("redirect_uri")
		state := parsed.Query().Get("state")
		token.challenge = parsed.Query().Get("code_challenge")
		go func() {
			for _, forged := range []string{
				"?error=access_denied&state=forged",
				"?code=auth-code-1&state=forged",
			} {
				resp, err := http.Get(redirect + forged)
				if err == nil {
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusBadRequest {
						t.Errorf("forged callback status = %d, want 400", resp.StatusCode)
					}
				}
			}
			for i := 0; i < 2; i++ { // genuine + duplicate
				resp, err := http.Get(redirect + "?code=auth-code-1&state=" + state)
				if err == nil {
					_ = resp.Body.Close()
				}
			}
		}()
		return nil
	})
	tokens, err := flow.Authorize(context.Background(), "gmail",
		OAuthCredentials{ClientID: "client-123", ClientSecret: "secret-123"}, "")
	if err != nil {
		t.Fatalf("Authorize after forged callbacks: %v", err)
	}
	if tokens.AccessToken != "access-1" {
		t.Fatalf("tokens = %+v", tokens)
	}
}

// TestOAuthRefreshAndDeadToken covers refresh rotation and the honest
// failure when the refresh token was revoked.
func TestOAuthRefreshAndDeadToken(t *testing.T) {
	token := newFakeTokenServer(t)
	flow := token.flow(nil)
	tokens, err := flow.Refresh(context.Background(), "outlook", OAuthCredentials{ClientID: "client-123"}, "refresh-1")
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if tokens.AccessToken != "access-r1" || tokens.RefreshToken != "refresh-r1" {
		t.Fatalf("tokens = %+v", tokens)
	}
	if _, err := flow.Refresh(context.Background(), "outlook", OAuthCredentials{ClientID: "client-123"}, "refresh-dead"); err == nil ||
		!strings.Contains(err.Error(), "revoked") {
		t.Fatalf("dead refresh err = %v", err)
	}
	if OAuthSupported("qq") || !OAuthSupported("gmail") || !OAuthSupported("outlook") {
		t.Fatal("OAuthSupported mismatch")
	}
}

// TestXOAuth2LoginAgainstFakeServers: IMAP AUTHENTICATE XOAUTH2 and
// SMTP AUTH XOAUTH2 with the access token as the secret; a wrong
// token is refused on both.
func TestXOAuth2LoginAgainstFakeServers(t *testing.T) {
	imapFake, imapTLS := fakemail.NewIMAP(t, false)
	imapFake.OAuthToken = "access-1"
	ihost, iport := imapFake.HostPort()
	g := &Generic{Timeout: 5 * time.Second, TLSConfig: imapTLS}
	settings := mail.Settings{
		Email: imapFake.User, ProviderKind: "gmail", AuthKind: mail.AuthOAuth2,
		IMAPHost: ihost, IMAPPort: iport, IMAPSecurity: mail.SecurityTLS,
	}
	if _, err := g.TestIMAP(context.Background(), settings, "access-1"); err != nil {
		t.Fatalf("TestIMAP XOAUTH2: %v", err)
	}
	if imapFake.AuthUsed != "XOAUTH2" {
		t.Fatalf("imap auth = %q, want XOAUTH2", imapFake.AuthUsed)
	}
	if _, err := g.TestIMAP(context.Background(), settings, "access-wrong"); err == nil {
		t.Fatal("TestIMAP with wrong token should fail")
	}

	smtpFake, smtpTLS := fakemail.NewSMTP(t, true, "XOAUTH2")
	smtpFake.OAuthToken = "access-1"
	shost, sport := smtpFake.HostPort()
	g2 := &Generic{Timeout: 5 * time.Second, TLSConfig: smtpTLS}
	settings.SMTPHost, settings.SMTPPort, settings.SMTPSecurity =
		shost, sport, mail.SecurityStartTLS
	if err := g2.TestSMTP(context.Background(), settings, "access-1"); err != nil {
		t.Fatalf("TestSMTP XOAUTH2: %v", err)
	}
	if smtpFake.AuthUsed != "XOAUTH2" {
		t.Fatalf("smtp auth = %q, want XOAUTH2", smtpFake.AuthUsed)
	}
	if err := g2.TestSMTP(context.Background(), settings, "access-wrong"); err == nil {
		t.Fatal("TestSMTP with wrong token should fail")
	}
}
