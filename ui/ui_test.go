package ui

import (
	"context"
	"testing"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
)

type fakeTester struct{}

func (fakeTester) TestIMAP(ctx context.Context, s mail.Settings, secret string) ([]mail.Folder, error) {
	return []mail.Folder{
		{Name: "INBOX", Delimiter: '/', Special: mail.SpecialInbox, Selectable: true},
		{Name: "Sent", Delimiter: '/', Special: mail.SpecialSent, Selectable: true},
	}, nil
}

func (fakeTester) TestSMTP(ctx context.Context, s mail.Settings, secret string) error { return nil }

// TestAccountFlowSmoke drives the P0 acceptance path in the tester: empty
// state, open the form, fill it, test the connection, save, see the account.
func TestAccountFlowSmoke(t *testing.T) {
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{}})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	state := newUIState(a)
	tt := gui.NewTester(state.view, 980, 760)
	tt.Frame()
	if !tt.HasText("还没有账号") {
		t.Fatalf("empty state missing; texts: %v", tt.Texts())
	}
	if err := tt.Click("添加账号"); err != nil {
		t.Fatalf("open form: %v", err)
	}
	tt.Frame()
	for _, want := range []string{"服务商", "邮箱地址", "密码 / 授权码", "连接测试", "测试并保存"} {
		if !tt.HasText(want) {
			t.Fatalf("form missing %q; texts: %v", want, tt.Texts())
		}
	}

	state.presetName = "QQ 邮箱"
	state.applyPreset(state.presetName)
	state.email = "user@qq.com"
	state.secret = "auth-code-1234"
	tt.Frame()
	if err := tt.Click("连接测试"); err != nil {
		t.Fatalf("test connection: %v", err)
	}
	tt.Frame()
	if !tt.HasText("连接成功，共 2 个文件夹") || !tt.HasText("INBOX（inbox）") {
		t.Fatalf("folder list missing; texts: %v", tt.Texts())
	}

	if err := tt.Click("测试并保存"); err != nil {
		t.Fatalf("save: %v", err)
	}
	tt.Frame()
	if !tt.HasText("user@qq.com") {
		t.Fatalf("saved account missing; texts: %v", tt.Texts())
	}
	if tt.HasText("auth-code-1234") {
		t.Fatal("secret leaked into the UI")
	}
	if len(state.accounts) != 1 {
		t.Fatalf("accounts = %d, want 1", len(state.accounts))
	}
}
