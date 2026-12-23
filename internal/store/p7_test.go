package store

import (
	"fmt"
	"testing"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/secretbox"
)

func p7Store(t *testing.T) (*Store, Account) {
	t.Helper()
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := OpenMemory(box)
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
	return st, account
}

// TestServerCountsAndPagination: unread/total come from the server
// counts (including unsynced older mail), local ops adjust them,
// and listing pages past the first 200.
func TestServerCountsAndPagination(t *testing.T) {
	st, account := p7Store(t)
	folder, err := st.UpsertFolder(account.ID, mail.Folder{
		Name: "INBOX", Delimiter: '/', Special: mail.SpecialInbox, Selectable: true})
	if err != nil {
		t.Fatal(err)
	}
	var present []mail.FlagState
	var msgs []mail.Message
	for uid := uint32(101); uid <= 350; uid++ {
		seen := uid%2 == 0
		present = append(present, mail.FlagState{UID: uid, Seen: seen})
		msgs = append(msgs, mail.Message{
			UID: uid, Subject: fmt.Sprintf("Msg %d", uid),
			FromAddr: "a@example.com", DateUnixMilli: int64(uid), Seen: seen,
		})
	}
	// Server has 600 total / 300 unread; only newest 250 stored.
	if err := st.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 42, UIDNext: 601,
		Present: present, New: msgs,
		ServerTotal: 600, ServerUnread: 300, UnsyncedOlder: 350, Partial: true,
	}); err != nil {
		t.Fatal(err)
	}
	folders, err := st.ListFolders(account.ID)
	if err != nil || len(folders) != 1 {
		t.Fatalf("folders = %+v, %v", folders, err)
	}
	if folders[0].Total != 600 || folders[0].Unread != 300 || folders[0].UnsyncedOlder != 350 {
		t.Fatalf("counts = total %d unread %d unsynced %d, want 600/300/350",
			folders[0].Total, folders[0].Unread, folders[0].UnsyncedOlder)
	}
	unread, err := st.UnreadByAccount()
	if err != nil || unread[account.ID] != 300 {
		t.Fatalf("UnreadByAccount = %v, %v; want 300", unread, err)
	}
	unified, err := st.UnifiedFolders()
	if err != nil || len(unified) == 0 || unified[0].Unread != 300 || unified[0].Total != 600 {
		t.Fatalf("unified = %+v, %v", unified, err)
	}
	// Cursor carries the backfill frontier.
	cursors, err := st.FolderCursors(account.ID)
	if err != nil || cursors["INBOX"].MinUID != 101 || cursors["INBOX"].MaxUID != 350 ||
		cursors["INBOX"].Stored != 250 {
		t.Fatalf("cursor = %+v, %v", cursors["INBOX"], err)
	}
	// Pagination past 200.
	page1, err := st.ListMessagesPage(account.ID, folder.ID, "", 200, 0)
	if err != nil || len(page1) != 200 {
		t.Fatalf("page1 = %d, %v", len(page1), err)
	}
	page2, err := st.ListMessagesPage(account.ID, folder.ID, "", 200, 200)
	if err != nil || len(page2) != 50 {
		t.Fatalf("page2 = %d, %v; want remaining 50", len(page2), err)
	}
	if page1[0].Message.UID != 350 || page2[len(page2)-1].Message.UID != 101 {
		t.Fatalf("page bounds %d .. %d", page1[0].Message.UID, page2[len(page2)-1].Message.UID)
	}
	// Marking one unseen message read moves the server-count badge.
	var unseenID int64
	for _, m := range page1 {
		if !m.Message.Seen {
			unseenID = m.ID
			break
		}
	}
	if _, err := st.EnqueueOp(PendingOp{
		AccountID: account.ID, LocalMessageID: unseenID, Kind: mail.OpMarkSeen,
		FolderID: folder.ID, FolderName: "INBOX", UID: 349, UIDValidity: 42,
	}); err != nil {
		t.Fatal(err)
	}
	folders, _ = st.ListFolders(account.ID)
	if folders[0].Unread != 299 {
		t.Fatalf("unread after local mark-seen = %d, want 299", folders[0].Unread)
	}
	// A partial-present batch deletes nothing.
	if err := st.ApplyFolderSync(account.ID, folder.ID, mail.FolderSync{
		Folder: folder.Folder, UIDValidity: 42, UIDNext: 601,
		PresentPartial: true,
		New: []mail.Message{{UID: 100, Subject: "Older", FromAddr: "a@example.com",
			DateUnixMilli: 100}},
		ServerTotal: 600, ServerUnread: 299, UnsyncedOlder: 349,
	}); err != nil {
		t.Fatal(err)
	}
	all, err := st.ListMessagesPage(account.ID, folder.ID, "", 1000, 0)
	if err != nil || len(all) != 251 {
		t.Fatalf("after partial batch = %d messages, %v; want 251 (nothing deleted)",
			len(all), err)
	}
}

// TestOAuthSecretStorageAndFlipClears: client_secret round-trips
// encrypted; flipping to password clears all OAuth state; duplicate
// email check is case-insensitive.
func TestOAuthSecretStorageAndFlipClears(t *testing.T) {
	box, _ := secretbox.FromKey(make([]byte, secretbox.KeySize))
	st, err := OpenMemory(box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings := mail.Settings{
		Email: "user@gmail.com", ProviderKind: "gmail",
		IMAPHost: "imap.gmail.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.gmail.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthOAuth2, OAuthClientID: "client-123",
	}
	account, err := st.CreateOAuthAccount(settings, "refresh-1", "secret-123")
	if err != nil {
		t.Fatal(err)
	}
	if secret, err := st.OAuthClientSecret(account.ID); err != nil || secret != "secret-123" {
		t.Fatalf("client secret = %q, %v", secret, err)
	}
	// Case-insensitive duplicate.
	dup := settings
	dup.Email = "USER@GMAIL.COM"
	if _, err := st.CreateOAuthAccount(dup, "refresh-2", ""); err == nil {
		t.Fatal("case-insensitive duplicate OAuth account accepted")
	}
	// Flip to password: OAuth fields cleared, password stored.
	settings.AuthKind = mail.AuthAppPassword
	if _, err := st.UpdateAccount(account.ID, settings, "app-password", true); err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetAccount(account.ID)
	if err != nil || stored.Settings.OAuthClientID != "" {
		t.Fatalf("oauth client_id residual: %+v, %v", stored.Settings, err)
	}
	if secret, _ := st.OAuthClientSecret(account.ID); secret != "" {
		t.Fatalf("client secret residual after flip: %q", secret)
	}
	if _, err := st.OAuthRefresh(account.ID); err == nil {
		t.Fatal("refresh token residual after flip to password")
	}
	if secret, err := st.Secret(account.ID); err != nil || secret != "app-password" {
		t.Fatalf("password secret = %q, %v", secret, err)
	}
}
