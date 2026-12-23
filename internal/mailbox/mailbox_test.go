package mailbox

import (
	"context"
	"errors"
	"testing"

	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mail"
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
	return New(st, tester, logging.Discard())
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
