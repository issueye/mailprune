package provider

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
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

// TestOAuthClientSecretExchangeAndRefresh: Gmail's token endpoint
// demands client_secret on both exchange and refresh; Outlook
// (public client) must not send one; a missing Gmail secret fails
// before any request; invalid_grant is classified.
func TestOAuthClientSecretExchangeAndRefresh(t *testing.T) {
	var forms []url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		forms = append(forms, r.Form)
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("refresh_token") == "refresh-dead" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"revoked"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "access-1", "refresh_token": "refresh-1", "expires_in": 3600})
	}))
	t.Cleanup(server.Close)
	flow := &OAuthFlow{
		Config: &OAuthConfig{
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
	creds := OAuthCredentials{ClientID: "client-123", ClientSecret: "secret-123"}
	if _, err := flow.Authorize(context.Background(), "gmail", creds, "user@gmail.com"); err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if _, err := flow.Refresh(context.Background(), "gmail", creds, "refresh-1"); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(forms) != 2 {
		t.Fatalf("token requests = %d, want 2", len(forms))
	}
	for i, form := range forms {
		if form.Get("client_secret") != "secret-123" || form.Get("client_id") != "client-123" {
			t.Fatalf("request %d form = %v, want client_id+client_secret", i, form)
		}
	}
	// Missing secret: refused locally, no request made.
	if _, err := flow.Refresh(context.Background(), "gmail",
		OAuthCredentials{ClientID: "client-123"}, "refresh-1"); !errors.Is(err, ErrClientSecretRequired) {
		t.Fatalf("Refresh without secret err = %v, want ErrClientSecretRequired", err)
	}
	if len(forms) != 2 {
		t.Fatal("missing-secret refresh hit the network")
	}
	// Dead refresh token classification.
	_, err := flow.Refresh(context.Background(), "gmail", creds, "refresh-dead")
	if !IsInvalidGrant(err) {
		t.Fatalf("dead refresh err = %v, want invalid_grant", err)
	}
	// Outlook config: no secret required, none sent even if supplied.
	forms = nil
	outlookFlow := &OAuthFlow{
		Config: &OAuthConfig{
			AuthURL: server.URL + "/authorize", TokenURL: server.URL + "/token",
			Scopes: []string{"mail"},
		},
	}
	if _, err := outlookFlow.Refresh(context.Background(), "outlook", creds, "refresh-1"); err != nil {
		t.Fatalf("Outlook Refresh: %v", err)
	}
	if forms[0].Has("client_secret") {
		t.Fatalf("Outlook refresh sent client_secret: %v", forms[0])
	}
	if !OAuthClientSecretRequired("gmail") || OAuthClientSecretRequired("outlook") {
		t.Fatal("OAuthClientSecretRequired mismatch")
	}
}

// TestOAuthTokenTimeout: a hung token endpoint fails inside the
// token timeout instead of hanging sync.
func TestOAuthTokenTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(1500 * time.Millisecond):
		}
	}))
	t.Cleanup(server.Close)
	flow := &OAuthFlow{
		Config:       &OAuthConfig{TokenURL: server.URL + "/token", Scopes: []string{"mail"}},
		TokenTimeout: 200 * time.Millisecond,
	}
	start := time.Now()
	_, err := flow.Refresh(context.Background(), "outlook",
		OAuthCredentials{ClientID: "c"}, "refresh-1")
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("hung token endpoint: err=%v elapsed=%v", err, time.Since(start))
	}
	if IsInvalidGrant(err) {
		t.Fatal("timeout must not classify as invalid_grant")
	}
}

// TestGmailLabelsExcludedAndArchiveTarget: virtual system labels
// are not synced (no duplicate bodies/counts), localized special
// folders map via SPECIAL-USE, and archive resolves to All Mail.
func TestGmailLabelsExcludedAndArchiveTarget(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	// Gmail has no Archive/Sent/... folders, only labels.
	for _, name := range []string{"Sent", "Drafts", "Trash", "Archive"} {
		fake.RemoveFolder(name)
	}
	fake.AddGmailLabels()
	raw := rawMail("Alice <alice@example.com>", "Hello",
		"Mon, 22 Dec 2026 08:00:00 +0800", "hello body")
	uid := fake.Append("INBOX", raw)
	fake.Append("[Gmail]/所有邮件", raw, `\Seen`)
	fake.Append("[Gmail]/重要", raw)
	fake.Append("[Gmail]/已加星标", raw, `\Flagged`)
	host, port := fake.HostPort()
	settings := mail.Settings{
		Email: fake.User, ProviderKind: "gmail",
		IMAPHost: host, IMAPPort: port, IMAPSecurity: mail.SecurityTLS,
	}
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	ctx := context.Background()

	folders, err := g.TestIMAP(ctx, settings, fake.Pass)
	if err != nil {
		t.Fatalf("TestIMAP: %v", err)
	}
	if !fake.LastListReturnSpecialUse() {
		t.Fatal("LIST did not request RETURN (SPECIAL-USE)")
	}
	byName := map[string]mail.Folder{}
	for _, f := range folders {
		byName[f.Name] = f
	}
	if f := byName["[Gmail]/所有邮件"]; f.Special != mail.SpecialAll || !f.Excluded {
		t.Fatalf("all mail = %+v, want special=all excluded (not archive)", f)
	}
	if f := byName["[Gmail]/重要"]; f.Special != mail.SpecialImportant || !f.Excluded {
		t.Fatalf("important = %+v", f)
	}
	if f := byName["[Gmail]/已加星标"]; f.Special != mail.SpecialFlagged || !f.Excluded {
		t.Fatalf("starred = %+v", f)
	}
	if f := byName["[Gmail]/已发送"]; f.Special != mail.SpecialSent || f.Excluded {
		t.Fatalf("localized sent = %+v, want sent via SPECIAL-USE", f)
	}

	result, err := g.Sync(ctx, settings, fake.Pass, nil)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	for _, fs := range result.Folders {
		if strings.HasPrefix(fs.Folder.Name, "[Gmail]/") &&
			fs.Folder.Special != mail.SpecialSent &&
			fs.Folder.Special != mail.SpecialDrafts &&
			fs.Folder.Special != mail.SpecialTrash &&
			fs.Folder.Special != mail.SpecialJunk {
			t.Fatalf("virtual label synced: %+v", fs.Folder)
		}
		if fs.Folder.Special == mail.SpecialArchive {
			t.Fatalf("archive role invented from labels: %+v", fs.Folder)
		}
	}

	// Archive: no \Archive folder exists, so the move lands in
	// All Mail (label removed from INBOX, message kept).
	outcomes, err := g.ApplyOps(ctx, settings, fake.Pass, []mail.RemoteOp{{
		Kind: mail.OpArchive, Folder: "INBOX", UID: uid,
		TargetSpecial: mail.SpecialArchive,
	}})
	if err != nil || len(outcomes) != 1 || outcomes[0].Status != mail.OpApplied {
		t.Fatalf("archive outcomes = %+v, %v", outcomes, err)
	}
	if len(fake.FolderMsgs("INBOX")) != 0 {
		t.Fatal("archived message still in INBOX")
	}
	if len(fake.FolderMsgs("[Gmail]/所有邮件")) != 2 {
		t.Fatalf("all mail = %d messages, want original + archived",
			len(fake.FolderMsgs("[Gmail]/所有邮件")))
	}
}

// TestIDHandshakeForNetEase: a server demanding ID before SELECT
// works for 163-kind accounts (response filtered at the conn layer),
// and other accounts do not send ID at all.
func TestIDHandshakeForNetEase(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	fake.SetRequireID(true)
	fake.Append("INBOX", rawMail("Alice <alice@example.com>", "Hi",
		"Mon, 22 Dec 2026 08:00:00 +0800", "body"))
	host, port := fake.HostPort()
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	ctx := context.Background()

	settings := mail.Settings{
		Email: fake.User, ProviderKind: "163",
		IMAPHost: host, IMAPPort: port, IMAPSecurity: mail.SecurityTLS,
	}
	result, err := g.Sync(ctx, settings, fake.Pass, nil)
	if err != nil {
		t.Fatalf("163 Sync with RequireID: %v", err)
	}
	if fake.IDCount() == 0 {
		t.Fatal("ID handshake not sent")
	}
	found := false
	for _, fs := range result.Folders {
		if fs.Folder.Name == "INBOX" && len(fs.New) == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("inbox not synced: %+v", result.Folders)
	}

	// A manual account against the same server gets the explicit
	// Unsafe Login hint instead of a silent failure, and no ID.
	fake2, clientTLS2 := fakemail.NewIMAP(t, false)
	fake2.SetRequireID(true)
	fake2.Append("INBOX", rawMail("Alice <alice@example.com>", "Hi",
		"Mon, 22 Dec 2026 08:00:00 +0800", "body"))
	host2, port2 := fake2.HostPort()
	g2 := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS2}
	_, err = g2.Sync(ctx, mail.Settings{
		Email: fake2.User, ProviderKind: "manual",
		IMAPHost: host2, IMAPPort: port2, IMAPSecurity: mail.SecurityTLS,
	}, fake2.Pass, nil)
	if err == nil || !strings.Contains(err.Error(), "ID 握手") {
		t.Fatalf("manual RequireID err = %v, want ID hint", err)
	}
	if fake2.IDCount() != 0 {
		t.Fatal("ID sent for a server that does not need it")
	}
}

// TestSyncChunkingAndBackfill: 600 messages sync as newest 500
// (partial, true server counts), then the older 100 backfill.
func TestSyncChunkingAndBackfill(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	for i := 1; i <= 600; i++ {
		flags := []string{`\Seen`}
		if i%2 == 0 {
			flags = nil // 300 unread
		}
		fake.Append("INBOX", rawMail("Alice <alice@example.com>",
			fmt.Sprintf("Msg %d", i), "Mon, 22 Dec 2026 08:00:00 +0800", "body"), flags...)
	}
	host, port := fake.HostPort()
	settings := mail.Settings{
		Email: fake.User, ProviderKind: "manual",
		IMAPHost: host, IMAPPort: port, IMAPSecurity: mail.SecurityTLS,
	}
	g := &Generic{Timeout: 30 * time.Second, TLSConfig: clientTLS}
	ctx := context.Background()

	result, err := g.Sync(ctx, settings, fake.Pass, nil)
	if err != nil {
		t.Fatalf("first Sync: %v", err)
	}
	if !result.Partial {
		t.Fatal("first sync of 600 should be partial")
	}
	var inboxNew, unsynced, serverTotal, serverUnread int
	var validity uint32
	var minUID, maxUID uint32
	for _, fs := range result.Folders {
		if fs.Folder.Name != "INBOX" {
			continue
		}
		validity = fs.UIDValidity
		serverTotal, serverUnread = fs.ServerTotal, fs.ServerUnread
		unsynced = fs.UnsyncedOlder
		for _, m := range fs.New {
			inboxNew++
			if minUID == 0 || m.UID < minUID {
				minUID = m.UID
			}
			if m.UID > maxUID {
				maxUID = m.UID
			}
		}
	}
	if inboxNew != 500 || minUID != 101 || maxUID != 600 {
		t.Fatalf("first chunk = %d msgs uid %d..%d, want 500 uid 101..600",
			inboxNew, minUID, maxUID)
	}
	if serverTotal != 600 || serverUnread != 300 || unsynced != 100 {
		t.Fatalf("counts total=%d unread=%d unsynced=%d, want 600/300/100",
			serverTotal, serverUnread, unsynced)
	}

	cursors := map[string]mail.FolderCursor{
		"INBOX": {UIDValidity: validity, MaxUID: maxUID, MinUID: minUID, Stored: 500},
	}
	result, err = g.Sync(ctx, settings, fake.Pass, cursors)
	if err != nil {
		t.Fatalf("backfill Sync: %v", err)
	}
	if result.Partial {
		t.Fatal("backfill round should complete the folder")
	}
	backfilled := 0
	for _, fs := range result.Folders {
		if fs.Folder.Name != "INBOX" {
			continue
		}
		if len(fs.New) > 0 && !fs.Backfill {
			t.Fatal("older slice not marked Backfill")
		}
		if fs.UnsyncedOlder != 0 {
			t.Fatalf("unsynced after backfill = %d", fs.UnsyncedOlder)
		}
		backfilled += len(fs.New)
	}
	if backfilled != 100 {
		t.Fatalf("backfilled = %d, want 100", backfilled)
	}
}

// TestSyncPerFolderFailureKeepsOthers: one folder's SELECT failure
// does not discard the folders that synced, and Listed is complete.
func TestSyncPerFolderFailureKeepsOthers(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	fake.Append("INBOX", rawMail("Alice <alice@example.com>", "Hi",
		"Mon, 22 Dec 2026 08:00:00 +0800", "body"))
	fake.Append("Sent", rawMail("Me <user@example.com>", "Sent one",
		"Mon, 22 Dec 2026 08:00:00 +0800", "body"), `\Seen`)
	fake.SetFailSelect("Sent", true)
	host, port := fake.HostPort()
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	result, err := g.Sync(context.Background(), mail.Settings{
		Email: fake.User, ProviderKind: "manual",
		IMAPHost: host, IMAPPort: port, IMAPSecurity: mail.SecurityTLS,
	}, fake.Pass, nil)
	if err == nil {
		t.Fatal("sync with a failing folder should report the error")
	}
	inboxOK := false
	for _, fs := range result.Folders {
		if fs.Folder.Name == "INBOX" && len(fs.New) == 1 {
			inboxOK = true
		}
	}
	if !inboxOK {
		t.Fatalf("inbox result lost on Sent failure: %+v", result.Folders)
	}
	listed := map[string]bool{}
	for _, f := range result.Listed {
		listed[f.Name] = true
	}
	if !listed["INBOX"] || !listed["Sent"] {
		t.Fatalf("Listed incomplete: %v", listed)
	}
}

// TestFetchBodiesOneLogin: batch body fetch logs in once.
func TestFetchBodiesOneLogin(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	var requests []BodyRequest
	for i := 1; i <= 3; i++ {
		uid := fake.Append("INBOX", rawMail("Alice <alice@example.com>",
			fmt.Sprintf("Body %d", i), "Mon, 22 Dec 2026 08:00:00 +0800",
			fmt.Sprintf("body text %d", i)))
		requests = append(requests, BodyRequest{Folder: "INBOX", UID: uid})
	}
	host, port := fake.HostPort()
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	before := fake.LoginCount()
	results, err := g.FetchBodies(context.Background(), mail.Settings{
		Email: fake.User, IMAPHost: host, IMAPPort: port,
		IMAPSecurity: mail.SecurityTLS,
	}, fake.Pass, requests)
	if err != nil {
		t.Fatalf("FetchBodies: %v", err)
	}
	if got := fake.LoginCount() - before; got != 1 {
		t.Fatalf("logins = %d, want 1 for the batch", got)
	}
	for i, result := range results {
		if result.Err != nil || !strings.Contains(result.Body.Text, fmt.Sprintf("body text %d", i+1)) {
			t.Fatalf("result %d = %+v", i, result)
		}
	}
}

// TestManualStartTLSBothProtocols: manual/enterprise configuration
// with STARTTLS on both IMAP and SMTP (143/587 style) connects.
func TestManualStartTLSBothProtocols(t *testing.T) {
	imapFake, clientTLS := fakemail.NewIMAP(t, true)
	smtpFake, _ := fakemail.NewSMTP(t, true, "PLAIN LOGIN")
	ihost, iport := imapFake.HostPort()
	shost, sport := smtpFake.HostPort()
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	settings := mail.Settings{
		Email: imapFake.User, ProviderKind: "manual",
		IMAPHost: ihost, IMAPPort: iport, IMAPSecurity: mail.SecurityStartTLS,
		SMTPHost: shost, SMTPPort: sport, SMTPSecurity: mail.SecurityStartTLS,
		AuthKind: mail.AuthPassword,
	}
	if _, err := g.TestIMAP(context.Background(), settings, imapFake.Pass); err != nil {
		t.Fatalf("TestIMAP STARTTLS manual: %v", err)
	}
	if err := g.TestSMTP(context.Background(), settings, smtpFake.Pass); err != nil {
		t.Fatalf("TestSMTP STARTTLS manual: %v", err)
	}
}

// TestTLSConfigNeverInsecure: an injected InsecureSkipVerify is
// forced off.
func TestTLSConfigNeverInsecure(t *testing.T) {
	g := &Generic{TLSConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // test input
	if g.tlsConfig("imap.example.com").InsecureSkipVerify {
		t.Fatal("tlsConfig kept InsecureSkipVerify=true")
	}
}
