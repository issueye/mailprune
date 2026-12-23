package mailbox

import (
	"context"
	"errors"
	"testing"

	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/secretbox"
	"github.com/learningdog1/mailprune/internal/store"
)

type fakeTester struct {
	imapErr error
	smtpErr error
	folders []mail.Folder
}

func (f *fakeTester) TestIMAP(ctx context.Context, s mail.Settings, secret string) ([]mail.Folder, error) {
	if f.imapErr != nil {
		return nil, f.imapErr
	}
	return f.folders, nil
}

func (f *fakeTester) TestSMTP(ctx context.Context, s mail.Settings, secret string) error {
	return f.smtpErr
}

func newService(t *testing.T, tester *fakeTester) *Service {
	t.Helper()
	box, err := secretbox.FromKey(make([]byte, secretbox.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return New(st, tester, nil, logging.Discard())
}

func TestAddAccountTestsBeforeSave(t *testing.T) {
	tester := &fakeTester{folders: []mail.Folder{{Name: "INBOX", Special: mail.SpecialInbox, Selectable: true}}}
	svc := newService(t, tester)
	input := AccountInput{
		Settings: mail.Settings{Email: "user@qq.com", ProviderKind: "qq"},
		Secret:   "auth-code",
	}
	account, result, err := svc.AddAccount(context.Background(), input)
	if err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	// Preset defaults filled the hosts.
	if account.Settings.IMAPHost != "imap.qq.com" || account.Settings.SMTPHost != "smtp.qq.com" {
		t.Fatalf("hosts not filled from preset: %+v", account.Settings)
	}
	if len(result.Folders) != 1 || result.Folders[0].Special != mail.SpecialInbox {
		t.Fatalf("folders = %+v", result.Folders)
	}
	accounts, _ := svc.ListAccounts(context.Background())
	if len(accounts) != 1 {
		t.Fatalf("accounts = %d, want 1", len(accounts))
	}
}

func TestAddAccountFailureDoesNotSave(t *testing.T) {
	tester := &fakeTester{imapErr: errors.New("IMAP 登录失败")}
	svc := newService(t, tester)
	_, _, err := svc.AddAccount(context.Background(), AccountInput{
		Settings: mail.Settings{Email: "user@qq.com", ProviderKind: "qq"},
		Secret:   "wrong",
	})
	if err == nil {
		t.Fatal("AddAccount should fail when the connection test fails")
	}
	accounts, _ := svc.ListAccounts(context.Background())
	if len(accounts) != 0 {
		t.Fatalf("failed account was saved: %+v", accounts)
	}
}

// TestNormalizeKeepsPresetStartTLS is the P0.1 regression: the form sends
// hosts/ports explicitly with empty security; the preset's STARTTLS must
// survive instead of defaulting to implicit TLS.
func TestNormalizeKeepsPresetStartTLS(t *testing.T) {
	for _, kind := range []string{"outlook", "icloud"} {
		preset, _ := provider.PresetByKind(kind)
		input, err := normalize(AccountInput{Settings: mail.Settings{
			Email: "user@" + kind + ".example", ProviderKind: kind,
			IMAPHost: preset.IMAPHost, IMAPPort: preset.IMAPPort,
			SMTPHost: preset.SMTPHost, SMTPPort: preset.SMTPPort,
			// Security and AuthKind left empty, as the P0 form sent them.
		}, Secret: "x"})
		if err != nil {
			t.Fatalf("%s normalize: %v", kind, err)
		}
		if input.Settings.SMTPSecurity != mail.SecurityStartTLS {
			t.Errorf("%s SMTPSecurity = %q, want starttls", kind, input.Settings.SMTPSecurity)
		}
		if input.Settings.IMAPSecurity != mail.SecurityTLS {
			t.Errorf("%s IMAPSecurity = %q, want tls", kind, input.Settings.IMAPSecurity)
		}
		if input.Settings.AuthKind == "" {
			t.Errorf("%s AuthKind not filled", kind)
		}
	}
	// Explicit user choice wins over the preset.
	input, err := normalize(AccountInput{Settings: mail.Settings{
		Email: "user@outlook.example", ProviderKind: "outlook",
		SMTPHost: "smtp.office365.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
	}, Secret: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if input.Settings.SMTPSecurity != mail.SecurityTLS || input.Settings.SMTPPort != 465 {
		t.Errorf("explicit settings overwritten: %+v", input.Settings)
	}
}
