package provider

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/fakemail"
	"github.com/learningdog1/mailprune/internal/mail"
)

func sendSettings(imapFake *fakemail.IMAP, smtpFake *fakemail.SMTP) mail.Settings {
	ihost, iport := imapFake.HostPort()
	shost, sport := smtpFake.HostPort()
	return mail.Settings{
		Email:    imapFake.User,
		IMAPHost: ihost, IMAPPort: iport, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: shost, SMTPPort: sport, SMTPSecurity: mail.SecurityTLS,
	}
}

// TestSendAppendDeleteAgainstFakes proves the P3 wire paths: SMTP
// submission captures envelope+raw, IMAP APPEND returns a UID, and
// DeleteMessage expunges exactly that copy.
func TestSendAppendDeleteAgainstFakes(t *testing.T) {
	imapFake, imapTLS := fakemail.NewIMAP(t, false)
	smtpFake, smtpTLS := fakemail.NewSMTP(t, false, "PLAIN LOGIN")
	settings := sendSettings(imapFake, smtpFake)
	// Both fakes share the test CA shape but not the cert; use the SMTP
	// one for SMTP and IMAP one for IMAP via two adapters.
	gSMTP := &Generic{Timeout: 10 * time.Second, TLSConfig: smtpTLS}
	gIMAP := &Generic{Timeout: 10 * time.Second, TLSConfig: imapTLS}
	ctx := context.Background()
	raw := []byte("From: user@example.com\r\nTo: a@example.com\r\n" +
		"Subject: hi\r\n\r\nbody\r\n")

	if err := gSMTP.Send(ctx, settings, smtpFake.Pass, settings.Email,
		[]string{"a@example.com", "bcc@example.com"}, raw); err != nil {
		t.Fatalf("Send: %v", err)
	}
	subs := smtpFake.Submissions()
	if len(subs) != 1 || subs[0].From != settings.Email ||
		len(subs[0].Rcpts) != 2 || !strings.Contains(subs[0].Raw, "Subject: hi") {
		t.Fatalf("submissions = %+v", subs)
	}

	uid, err := gIMAP.Append(ctx, settings, imapFake.Pass, "Sent",
		[]string{`\Seen`}, raw)
	if err != nil || uid == 0 {
		t.Fatalf("Append uid=%d err=%v", uid, err)
	}
	msgs := imapFake.FolderMsgs("Sent")
	if len(msgs) != 1 || msgs[0].UID != uid ||
		!strings.Contains(msgs[0].Raw, "Subject: hi") {
		t.Fatalf("sent folder = %+v", msgs)
	}
	if err := gIMAP.DeleteMessage(ctx, settings, imapFake.Pass, "Sent", uid); err != nil {
		t.Fatalf("DeleteMessage: %v", err)
	}
	if msgs := imapFake.FolderMsgs("Sent"); len(msgs) != 0 {
		t.Fatalf("after delete sent = %+v", msgs)
	}
}

// TestSendFailureStages: RCPT refusal is safely retryable, a DATA-phase
// drop is ambiguous and must be flagged as such.
func TestSendFailureStages(t *testing.T) {
	imapFake, _ := fakemail.NewIMAP(t, false)
	smtpFake, smtpTLS := fakemail.NewSMTP(t, false, "LOGIN")
	settings := sendSettings(imapFake, smtpFake)
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: smtpTLS}
	ctx := context.Background()
	raw := []byte("Subject: x\r\n\r\nbody\r\n")

	smtpFake.SetRejectRcpt(true)
	err := g.Send(ctx, settings, smtpFake.Pass, settings.Email,
		[]string{"a@example.com"}, raw)
	if err == nil || IsAmbiguousSend(err) {
		t.Fatalf("rcpt failure err = %v, want non-ambiguous", err)
	}
	smtpFake.SetRejectRcpt(false)
	smtpFake.SetDropData(true)
	err = g.Send(ctx, settings, smtpFake.Pass, settings.Email,
		[]string{"a@example.com"}, raw)
	if err == nil || !IsAmbiguousSend(err) {
		t.Fatalf("data drop err = %v, want ambiguous", err)
	}
	if subs := smtpFake.Submissions(); len(subs) != 0 {
		t.Fatalf("dropped submission captured: %+v", subs)
	}
}
