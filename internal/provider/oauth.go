package provider

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
)

// OAuthConfig is one provider's OAuth2 endpoints and scopes. This is
// provider-private surface: it never leaves this package except as the
// neutral Tokens result.
type OAuthConfig struct {
	AuthURL  string
	TokenURL string
	Scopes   []string
	// ExtraAuthParams ride on the authorize URL (e.g. offline access).
	ExtraAuthParams map[string]string
	// ClientSecretRequired: the token endpoint demands the desktop
	// app's client_secret on exchange and refresh (Google installed
	// apps: the "secret" is not actually secret, but it is required).
	// Public-client providers (Microsoft) must not send one.
	ClientSecretRequired bool
}

// OAuthCredentials is the user-registered desktop app identity.
type OAuthCredentials struct {
	ClientID     string
	ClientSecret string
}

// TokenError is a token-endpoint rejection with its OAuth error code,
// so callers can tell a dead refresh token (invalid_grant: the user
// must re-authorize) from a transient network/5xx failure (retry).
type TokenError struct {
	Code   string
	Status int
	Detail string
}

func (e *TokenError) Error() string {
	if e.Detail != "" {
		return "OAuth token 请求被拒: " + e.Code + ": " + e.Detail
	}
	return "OAuth token 请求被拒: " + e.Code
}

// ErrClientSecretRequired means the provider needs a client_secret
// the account does not have stored (e.g. created before it was
// collected); re-authorization with the secret fixes it.
var ErrClientSecretRequired = errors.New("该服务商 OAuth 需要 client_secret，请重新授权并填写")

// IsInvalidGrant reports whether err is the token endpoint saying
// the refresh token itself is dead (revoked/expired) — the only
// refresh failure that means "re-authorize", as opposed to network
// or server errors that merely fail this sync.
func IsInvalidGrant(err error) bool {
	var tokenErr *TokenError
	return errors.As(err, &tokenErr) && tokenErr.Code == "invalid_grant"
}

var oauthConfigs = map[string]OAuthConfig{
	"gmail": {
		AuthURL:  "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL: "https://oauth2.googleapis.com/token",
		Scopes:   []string{"https://mail.google.com/"},
		ExtraAuthParams: map[string]string{
			"access_type": "offline",
			"prompt":      "consent",
		},
		ClientSecretRequired: true,
	},
	"outlook": {
		AuthURL:  "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
		TokenURL: "https://login.microsoftonline.com/common/oauth2/v2.0/token",
		Scopes: []string{
			"https://outlook.office.com/IMAP.AccessAsUser.All",
			"https://outlook.office.com/SMTP.Send",
			"offline_access",
		},
	},
}

// OAuthSupported reports whether a preset kind offers OAuth2 login.
func OAuthSupported(kind string) bool {
	_, ok := oauthConfigs[kind]
	return ok
}

// Tokens is one OAuth2 token response. RefreshToken may be empty on a
// refresh that does not rotate it; callers keep the stored one then.
type Tokens struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

// OAuthFlow runs the authorization-code + PKCE flow with a loopback
// redirect. The zero value uses the real provider endpoints and opens
// the system browser; tests inject endpoints, HTTP client and opener.
type OAuthFlow struct {
	// Config overrides the preset endpoints (tests).
	Config *OAuthConfig
	// HTTPClient talks to the token endpoint; nil means http.DefaultClient.
	HTTPClient *http.Client
	// OpenBrowser opens the authorize URL; nil means the OS default.
	OpenBrowser func(url string) error
	// Timeout bounds waiting for the loopback callback.
	Timeout time.Duration
	// TokenTimeout bounds one token-endpoint request (exchange or
	// refresh); a hung endpoint must not hang sync forever.
	TokenTimeout time.Duration
	// Proxy, when enabled, tunnels token requests through it (the
	// mailbox layer resolves the account's effective proxy). The
	// system-browser authorize page is not proxied — only the
	// token exchange/refresh this flow performs itself.
	Proxy mail.Proxy
	// TLSConfig overrides token-request TLS (tests point RootCAs at
	// a local CA); nil means system roots. Verification is never
	// disabled by this package.
	TLSConfig *tls.Config
}

func (f *OAuthFlow) config(kind string) (OAuthConfig, error) {
	if f != nil && f.Config != nil {
		return *f.Config, nil
	}
	cfg, ok := oauthConfigs[kind]
	if !ok {
		return OAuthConfig{}, fmt.Errorf("该服务商不支持 OAuth 登录")
	}
	return cfg, nil
}

func (f *OAuthFlow) httpClient() *http.Client {
	if f != nil && f.HTTPClient != nil {
		return f.HTTPClient
	}
	if f != nil && f.Proxy.Enabled() {
		p := f.Proxy
		// Explicit proxy: tunnel every token request through it and
		// ignore environment proxies — a proxy failure must surface,
		// never fall back to a direct connection. TLS verification
		// stays the transport default (system roots, ServerName
		// from the token URL).
		return &http.Client{Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, portText, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				port, err := strconv.Atoi(portText)
				if err != nil {
					return nil, err
				}
				return dialThroughProxy(ctx, p, host, port)
			},
			TLSClientConfig:       f.TLSConfig,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}}
	}
	return http.DefaultClient
}

func randomToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// pkceChallenge is the S256 code challenge for a verifier.
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Authorize runs the full flow: loopback listener on a random port,
// browser to the authorize URL, state-checked callback, code exchange.
// The listener closes on success, error, context cancel or timeout.
func (f *OAuthFlow) Authorize(ctx context.Context, kind string, creds OAuthCredentials, email string) (Tokens, error) {
	cfg, err := f.config(kind)
	if err != nil {
		return Tokens{}, err
	}
	creds.ClientID = strings.TrimSpace(creds.ClientID)
	creds.ClientSecret = strings.TrimSpace(creds.ClientSecret)
	if creds.ClientID == "" {
		return Tokens{}, fmt.Errorf("请填写 OAuth client_id（注册方法见 README）")
	}
	if cfg.ClientSecretRequired && creds.ClientSecret == "" {
		return Tokens{}, fmt.Errorf("请填写 OAuth client_secret（桌面应用的 secret 非机密，注册时与 client_id 一起生成，见 README）")
	}
	clientID := creds.ClientID
	verifier, err := randomToken()
	if err != nil {
		return Tokens{}, err
	}
	state, err := randomToken()
	if err != nil {
		return Tokens{}, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return Tokens{}, fmt.Errorf("OAuth 本地回调服务启动失败: %w", err)
	}
	defer func() { _ = ln.Close() }()
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)

	type result struct {
		code string
		err  error
	}
	results := make(chan result, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// State first, constant-time: a local process racing a bogus
		// error/code request at the loopback port must not abort or
		// hijack the real authorization — invalid callbacks are
		// refused and the flow keeps waiting for the genuine one.
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "<p>state 校验失败。</p>")
			return
		}
		deliver := func(res result) {
			// Non-blocking: a duplicate callback (browser retry,
			// double submit) must not wedge the handler.
			select {
			case results <- res:
			default:
			}
		}
		switch {
		case q.Get("error") != "":
			_, _ = io.WriteString(w, "<p>授权失败，可以关闭此页回到 MailPrune。</p>")
			deliver(result{err: fmt.Errorf("OAuth 授权被拒绝: %s", q.Get("error"))})
		case q.Get("code") == "":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "<p>回调缺少授权码。</p>")
			deliver(result{err: fmt.Errorf("OAuth 回调缺少授权码")})
		default:
			_, _ = io.WriteString(w, "<p>授权成功，可以关闭此页回到 MailPrune。</p>")
			deliver(result{code: q.Get("code")})
		}
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(ln) }()
	defer func() { _ = server.Close() }()

	params := url.Values{
		"client_id":             {clientID},
		"response_type":         {"code"},
		"redirect_uri":          {redirectURI},
		"scope":                 {strings.Join(cfg.Scopes, " ")},
		"state":                 {state},
		"code_challenge":        {pkceChallenge(verifier)},
		"code_challenge_method": {"S256"},
	}
	if email != "" {
		params.Set("login_hint", email)
	}
	for k, v := range cfg.ExtraAuthParams {
		params.Set(k, v)
	}
	authURL := cfg.AuthURL + "?" + params.Encode()
	open := f.OpenBrowser
	if open == nil {
		open = openBrowser
	}
	if err := open(authURL); err != nil {
		return Tokens{}, fmt.Errorf("打开浏览器失败，请手动打开授权页: %w", err)
	}

	timeout := 5 * time.Minute
	if f.Timeout > 0 {
		timeout = f.Timeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return Tokens{}, ctx.Err()
	case <-timer.C:
		return Tokens{}, fmt.Errorf("OAuth 授权超时，请重试")
	case res := <-results:
		if res.err != nil {
			return Tokens{}, res.err
		}
		form := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {res.code},
			"redirect_uri":  {redirectURI},
			"client_id":     {clientID},
			"code_verifier": {verifier},
		}
		if cfg.ClientSecretRequired {
			form.Set("client_secret", creds.ClientSecret)
		}
		return f.exchange(ctx, cfg, form)
	}
}

// Refresh exchanges a refresh token for a fresh access token.
func (f *OAuthFlow) Refresh(ctx context.Context, kind string, creds OAuthCredentials, refreshToken string) (Tokens, error) {
	cfg, err := f.config(kind)
	if err != nil {
		return Tokens{}, err
	}
	creds.ClientID = strings.TrimSpace(creds.ClientID)
	creds.ClientSecret = strings.TrimSpace(creds.ClientSecret)
	if cfg.ClientSecretRequired && creds.ClientSecret == "" {
		return Tokens{}, ErrClientSecretRequired
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {creds.ClientID},
		"scope":         {strings.Join(cfg.Scopes, " ")},
	}
	if cfg.ClientSecretRequired {
		form.Set("client_secret", creds.ClientSecret)
	}
	return f.exchange(ctx, cfg, form)
}

// OAuthClientSecretRequired reports whether a preset kind's token
// endpoint demands a client_secret, for the add-account form.
func OAuthClientSecretRequired(kind string) bool {
	cfg, ok := oauthConfigs[kind]
	return ok && cfg.ClientSecretRequired
}

func (f *OAuthFlow) exchange(ctx context.Context, cfg OAuthConfig, form url.Values) (Tokens, error) {
	timeout := 30 * time.Second
	if f != nil && f.TokenTimeout > 0 {
		timeout = f.TokenTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.TokenURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := f.httpClient().Do(req)
	if err != nil {
		return Tokens{}, fmt.Errorf("OAuth token 请求失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Tokens{}, err
	}
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
		ErrorDesc    string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return Tokens{}, fmt.Errorf("OAuth token 响应无法解析（HTTP %d）", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK || payload.AccessToken == "" {
		code := payload.Error
		if code == "" {
			code = fmt.Sprintf("http_%d", resp.StatusCode)
		}
		return Tokens{}, &TokenError{Code: code, Status: resp.StatusCode, Detail: payload.ErrorDesc}
	}
	expires := time.Hour
	if payload.ExpiresIn > 0 {
		expires = time.Duration(payload.ExpiresIn) * time.Second
	}
	return Tokens{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
		ExpiresAt:    time.Now().Add(expires),
	}, nil
}

// openBrowser opens url in the OS default browser.
func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

// xoauth2Client is the SASL XOAUTH2 mechanism (go-sasl ships
// OAUTHBEARER, which Gmail/Outlook mail endpoints do not accept).
// Wire format: user=<email>\x01auth=Bearer <token>\x01\x01; a server
// challenge is an error JSON the client answers with an empty string.
type xoauth2Client struct {
	email string
	token string
}

func (c *xoauth2Client) Start() (string, []byte, error) {
	return "XOAUTH2", []byte("user=" + c.email + "\x01auth=Bearer " + c.token + "\x01\x01"), nil
}

func (c *xoauth2Client) Next(challenge []byte) ([]byte, error) {
	// Any challenge means the server rejected the token (it sends a
	// JSON error); answer empty so it returns the real failure.
	return []byte{}, nil
}
