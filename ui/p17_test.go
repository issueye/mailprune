package ui

import (
	"strings"
	"testing"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

// TestProxyModalSave drives the global proxy dialog: open, pick
// SOCKS5, fill the endpoint, save, and the mailbox layer holds it
// (password masked on read). Reopening shows the mask placeholder
// state, and switching back to direct clears it.
func TestProxyModalSave(t *testing.T) {
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 820)
	tt.Frame()

	state.openProxyModal()
	tt.Frame()
	if !state.proxyModal || !tt.HasText("网络代理") || !tt.HasText("直连（已选）") {
		t.Fatalf("proxy modal not open on direct; texts: %v", tt.Texts())
	}
	if err := tt.Click("SOCKS5"); err != nil {
		t.Fatalf("pick SOCKS5: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("代理服务器") || !tt.HasText("测试代理") {
		t.Fatalf("proxy fields missing; texts: %v", tt.Texts())
	}
	state.globalProxy.host = "127.0.0.1"
	state.globalProxy.port = "1080"
	state.globalProxy.username = "u1"
	state.globalProxy.password = "proxy-pass"
	tt.Frame()
	if err := tt.Click("保存"); err != nil {
		t.Fatalf("save: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if state.proxyModal {
		t.Fatal("modal should close after save")
	}
	p, mask, err := a.Mailbox.GlobalProxy()
	if err != nil || p.Kind != mail.ProxySOCKS5 || p.Host != "127.0.0.1" ||
		p.Port != 1080 || p.Password != "" || mask == "" {
		t.Fatalf("saved global proxy = %+v mask %q err %v", p, mask, err)
	}
	if strings.Contains(state.note, "proxy-pass") {
		t.Fatalf("note leaks proxy password: %q", state.note)
	}

	// Reopen: saved endpoint + mask loaded, password field empty.
	state.openProxyModal()
	tt.Frame()
	if state.globalProxy.kind != mail.ProxySOCKS5 || state.globalProxy.password != "" ||
		state.globalProxy.mask == "" {
		t.Fatalf("reopened form = %+v", state.globalProxy)
	}
	if err := tt.Click("直连"); err != nil {
		t.Fatalf("pick direct: %v", err)
	}
	tt.Frame()
	if err := tt.Click("保存"); err != nil {
		t.Fatalf("save direct: %v", err)
	}
	tt.Frame()
	if p, _, _ := a.Mailbox.GlobalProxy(); p.Enabled() {
		t.Fatalf("direct save kept proxy: %+v", p)
	}
}

// TestAccountFormProxySection: the account form offers
// inherit/direct/custom, custom expands endpoint fields, and the
// form input carries the choice.
func TestAccountFormProxySection(t *testing.T) {
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{}, Syncer: fakeSyncer{}})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	state := newUIState(a)
	state.showForm = true
	tt := gui.NewTester(state.view, 1240, 1000)
	tt.Frame()
	if !tt.HasText("跟随全局（已选）") || !tt.HasText("自定义") {
		t.Fatalf("proxy mode picker missing; texts: %v", tt.Texts())
	}
	if err := tt.Click("自定义"); err != nil {
		t.Fatalf("pick custom: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	if state.proxyMode != mail.ProxyCustom || !tt.HasText("自定义代理类型") ||
		!tt.HasText("代理服务器") {
		t.Fatalf("custom fields missing; mode=%q texts: %v", state.proxyMode, tt.Texts())
	}
	state.email = "user@example.com"
	state.accountProxy.host = "proxy.local"
	state.accountProxy.port = "8080"
	input, err := state.input()
	if err != nil {
		t.Fatal(err)
	}
	if input.Settings.ProxyMode != mail.ProxyCustom ||
		input.Settings.Proxy.Kind != mail.ProxySOCKS5 ||
		input.Settings.Proxy.Host != "proxy.local" || input.Settings.Proxy.Port != 8080 {
		t.Fatalf("form input proxy = mode %q %+v", input.Settings.ProxyMode, input.Settings.Proxy)
	}
}

// TestProxySummary pins the account-detail wording (no credentials).
func TestProxySummary(t *testing.T) {
	cases := []struct {
		set  mail.Settings
		want string
	}{
		{mail.Settings{ProxyMode: mail.ProxyInherit}, "跟随全局代理"},
		{mail.Settings{}, "跟随全局代理"},
		{mail.Settings{ProxyMode: mail.ProxyDirect}, "直连（不经全局代理）"},
		{mail.Settings{ProxyMode: mail.ProxyCustom, Proxy: mail.Proxy{
			Kind: mail.ProxyHTTP, Host: "proxy.local", Port: 8080, Password: "x"}},
			"自定义 HTTP CONNECT proxy.local:8080"},
	}
	for _, tc := range cases {
		if got := proxySummary(tc.set); got != tc.want {
			t.Errorf("proxySummary(%+v) = %q, want %q", tc.set.ProxyMode, got, tc.want)
		}
	}
}
