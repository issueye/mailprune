package provider

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/fakemail"
	"github.com/learningdog1/mailprune/internal/mail"
)

func rawMail(from, subject, date, body string) string {
	return "From: " + from + "\r\nTo: user@example.com\r\nSubject: " + subject +
		"\r\nDate: " + date + "\r\nMessage-Id: <" + subject + "@example.com>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" + body + "\r\n"
}

const htmlMail = "From: News <news@example.com>\r\nTo: user@example.com\r\n" +
	"Subject: Weekly\r\nDate: Mon, 22 Dec 2026 09:00:00 +0800\r\n" +
	"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"b\"\r\n\r\n" +
	"--b\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" +
	"<html><body><p>Hello <b>world</b></p><a href=\"https://real.example/path\">点击查看</a><img src=\"https://tracker.example/p.gif\"></body></html>\r\n" +
	"--b\r\nContent-Type: application/pdf; name=\"report.pdf\"\r\n" +
	"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
	"Content-Transfer-Encoding: base64\r\n\r\nUERG\r\n--b--\r\n"

// TestSyncIncrementalAgainstFake proves the sync acceptance path on the
// real wire: first sync fetches envelopes+structure, second sync only
// the new UID, expunged mail leaves the present set, flags reconcile;
// bodies and attachment parts then fetch on demand (P2).
func TestSyncIncrementalAgainstFake(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	host, port := fake.HostPort()
	settings := mail.Settings{Email: fake.User, IMAPHost: host, IMAPPort: port,
		IMAPSecurity: mail.SecurityTLS}
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	ctx := context.Background()

	uid1 := fake.Append("INBOX", rawMail("Alice <alice@example.com>", "First",
		"Mon, 22 Dec 2026 08:00:00 +0800", "first body"))
	uid2 := fake.Append("INBOX", htmlMail, `\Seen`)
	fake.Append("Sent", rawMail("Me <user@example.com>", "Sent one",
		"Mon, 22 Dec 2026 08:30:00 +0800", "sent body"), `\Seen`)

	result, err := g.Sync(ctx, settings, fake.Pass, nil)
	if err != nil {
		t.Fatalf("first Sync: %v", err)
	}
	var inbox *mail.FolderSync
	for i := range result.Folders {
		if result.Folders[i].Folder.Name == "INBOX" {
			inbox = &result.Folders[i]
		}
	}
	if inbox == nil || len(inbox.New) != 2 || len(inbox.Present) != 2 {
		t.Fatalf("inbox sync = %+v", inbox)
	}
	// P2: sync is envelope + structure only; bodies arrive on demand.
	first, weekly := inbox.New[0], inbox.New[1]
	if first.Subject != "First" || first.FromAddr != "alice@example.com" ||
		first.FromName != "Alice" || first.Seen || first.BodyFetched || first.BodyText != "" {
		t.Fatalf("first message = %+v", first)
	}
	if !weekly.Seen || !weekly.HasAttachments || weekly.BodyFetched ||
		len(weekly.Attachments) != 1 || weekly.Attachments[0].Filename != "report.pdf" ||
		weekly.Attachments[0].PartID != "2" || weekly.Attachments[0].Encoding != "base64" ||
		weekly.Attachments[0].MimeType != "application/pdf" {
		t.Fatalf("html message structure = %+v", weekly)
	}

	// On-demand body: HTML converted, remote images flagged, link domain real.
	body, _, err := g.FetchBody(ctx, settings, fake.Pass, "INBOX", uid2)
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if !body.RemoteImages || !strings.Contains(body.Text, "Hello world") ||
		strings.Contains(body.Text, "<p>") {
		t.Fatalf("fetched body = %+v", body)
	}
	if len(body.Links) != 1 || body.Links[0].Domain != "real.example" ||
		body.Links[0].Text != "点击查看" {
		t.Fatalf("links = %+v", body.Links)
	}
	plain, _, err := g.FetchBody(ctx, settings, fake.Pass, "INBOX", uid1)
	if err != nil || !strings.Contains(plain.Text, "first body") {
		t.Fatalf("plain body = %+v, %v", plain, err)
	}

	// On-demand attachment part, transfer-decoded.
	var buf bytes.Buffer
	_, err = g.FetchAttachment(ctx, settings, fake.Pass, "INBOX", uid2, "2", "base64", &buf)
	data := buf.Bytes()
	if err != nil || string(data) != "PDF" {
		t.Fatalf("attachment = %q, %v", data, err)
	}
	if inbox.UIDValidity == 0 || inbox.UIDNext <= uid2 {
		t.Fatalf("validity/next = %d/%d", inbox.UIDValidity, inbox.UIDNext)
	}

	// Mutate: one new, one expunged, one flag flip.
	uid3 := fake.Append("INBOX", rawMail("Bob <bob@example.com>", "Third",
		"Tue, 23 Dec 2026 08:00:00 +0800", "third body"))
	fake.Expunge("INBOX", uid1)
	fake.SetFlags("INBOX", uid2, `\Seen`, `\Flagged`)

	cursors := map[string]mail.FolderCursor{
		"INBOX": {UIDValidity: inbox.UIDValidity, MaxUID: uid2},
	}
	result, err = g.Sync(ctx, settings, fake.Pass, cursors)
	if err != nil {
		t.Fatalf("second Sync: %v", err)
	}
	for i := range result.Folders {
		if result.Folders[i].Folder.Name == "INBOX" {
			inbox = &result.Folders[i]
		}
	}
	if len(inbox.New) != 1 || inbox.New[0].UID != uid3 || inbox.New[0].Subject != "Third" {
		t.Fatalf("incremental new = %+v, want only uid %d", inbox.New, uid3)
	}
	if len(inbox.Present) != 2 {
		t.Fatalf("present = %+v, want 2 after expunge", inbox.Present)
	}
	for _, flag := range inbox.Present {
		if flag.UID == uid1 {
			t.Fatal("expunged uid still present")
		}
		if flag.UID == uid2 && (!flag.Seen || !flag.Flagged) {
			t.Fatalf("flags not reconciled: %+v", flag)
		}
	}

	// UIDValidity reset refetches everything present.
	cursors["INBOX"] = mail.FolderCursor{UIDValidity: 9999, MaxUID: uid3}
	result, err = g.Sync(ctx, settings, fake.Pass, cursors)
	if err != nil {
		t.Fatalf("validity-reset Sync: %v", err)
	}
	for i := range result.Folders {
		if result.Folders[i].Folder.Name == "INBOX" {
			inbox = &result.Folders[i]
		}
	}
	if len(inbox.New) != 2 {
		t.Fatalf("validity reset new = %d, want 2", len(inbox.New))
	}
}

// TestWatchIdleReturnsOnNewMail: IDLE wakes when mail arrives.
func TestWatchIdleReturnsOnNewMail(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	host, port := fake.HostPort()
	settings := mail.Settings{Email: fake.User, IMAPHost: host, IMAPPort: port,
		IMAPSecurity: mail.SecurityTLS}
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	notified := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- g.Watch(ctx, settings, fake.Pass, func() { notified <- struct{}{} })
	}()
	// Give IDLE a moment to arm, then deliver mail.
	time.Sleep(300 * time.Millisecond)
	fake.Append("INBOX", rawMail("Carol <carol@example.com>", "Ping",
		"Tue, 23 Dec 2026 09:00:00 +0800", "ping"))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Watch: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not return after new mail")
	}
	select {
	case <-notified:
	default:
		t.Fatal("notify not called")
	}
}
