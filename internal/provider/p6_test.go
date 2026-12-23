package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/learningdog1/mailprune/internal/fakemail"
	"github.com/learningdog1/mailprune/internal/mail"
)

func p6Settings(t *testing.T, fake *fakemail.IMAP) mail.Settings {
	t.Helper()
	host, port := fake.HostPort()
	return mail.Settings{Email: fake.User, IMAPHost: host, IMAPPort: port,
		IMAPSecurity: mail.SecurityTLS}
}

// TestCharsetReaderLabels: legacy labels resolve through the x/text
// tables (GBK/GB2312/Big5/windows-1252/Shift_JIS), unknown ones error.
func TestCharsetReaderLabels(t *testing.T) {
	cases := []struct {
		label string
		raw   []byte
		want  string
	}{
		{"gbk", []byte{0xd6, 0xd0, 0xce, 0xc4}, "中文"},
		{"gb2312", []byte{0xd6, 0xd0, 0xce, 0xc4}, "中文"},
		{"gb18030", []byte{0xd6, 0xd0, 0xce, 0xc4}, "中文"},
		{"big5", []byte{0xa4, 0xa4, 0xa4, 0xe5}, "中文"},
		{"windows-1252", []byte{'c', 'a', 'f', 0xe9, ' ', 0x93, 'x', 0x94}, "café “x”"},
		{"iso-8859-1", []byte{'c', 'a', 'f', 0xe9}, "café"},
		{"shift_jis", []byte{0x93, 0xfa, 0x96, 0x7b}, "日本"},
		{"euc-kr", []byte{0xc7, 0xd1, 0xb1, 0xb9}, "한국"},
	}
	for _, tc := range cases {
		r, err := charsetReader(tc.label, strings.NewReader(string(tc.raw)))
		if err != nil {
			t.Fatalf("%s: %v", tc.label, err)
		}
		out, err := io.ReadAll(r)
		if err != nil || string(out) != tc.want {
			t.Fatalf("%s decoded = %q, %v; want %q", tc.label, out, err, tc.want)
		}
	}
	if _, err := charsetReader("x-no-such-charset", strings.NewReader("x")); err == nil {
		t.Fatal("unknown charset accepted")
	}
}

// TestGBKMessageSyncAndFetch: a GBK subject/body mail syncs with a
// readable subject and fetches a readable UTF-8 body.
func TestGBKMessageSyncAndFetch(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	settings := p6Settings(t, fake)
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	ctx := context.Background()
	uid := fake.Append("INBOX", fakemail.GBKMessage(
		"Alice <alice@example.com>", "发布计划确认", "本周五下午发版，请确认清单。"))

	result, err := g.Sync(ctx, settings, fake.Pass, nil)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	var inbox *mail.FolderSync
	for i := range result.Folders {
		if result.Folders[i].Folder.Name == "INBOX" {
			inbox = &result.Folders[i]
		}
	}
	if inbox == nil || len(inbox.New) != 1 ||
		inbox.New[0].Subject != "发布计划确认" {
		t.Fatalf("gbk envelope = %+v", inbox)
	}
	body, _, err := g.FetchBody(ctx, settings, fake.Pass, "INBOX", uid)
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if !strings.Contains(body.Text, "本周五下午发版，请确认清单") {
		t.Fatalf("gbk body = %q, want readable Chinese", body.Text)
	}
}

// nestedMail: mixed > (alternative > text+html), (related > html +
// unnamed inline png + unnamed gif), pdf attachment. BODYSTRUCTURE
// paths: image 2.2, gif 2.3, pdf 3. Leaf counting would say 4/5/6.
func nestedMail() string {
	b64 := base64.StdEncoding.EncodeToString
	return "From: Alice <alice@example.com>\r\nTo: user@example.com\r\n" +
		"Subject: Nested\r\nDate: Mon, 22 Dec 2026 08:00:00 +0800\r\n" +
		"Message-Id: <nested@example.com>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n" +
		"--mix\r\nContent-Type: multipart/alternative; boundary=\"alt\"\r\n\r\n" +
		"--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nplain body\r\n" +
		"--alt\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>html body</p>\r\n" +
		"--alt--\r\n" +
		"--mix\r\nContent-Type: multipart/related; boundary=\"rel\"\r\n\r\n" +
		"--rel\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" +
		"<p>see <img src=\"cid:img1\"></p>\r\n" +
		"--rel\r\nContent-Type: image/png\r\nContent-Id: <img1>\r\n" +
		"Content-Disposition: inline\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		b64([]byte("PNGDATA")) + "\r\n" +
		"--rel\r\nContent-Type: image/gif\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		b64([]byte("GIFDATA")) + "\r\n" +
		"--rel--\r\n" +
		"--mix\r\nContent-Type: application/pdf; name=\"report.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		b64([]byte("PDFDATA")) + "\r\n" +
		"--mix--\r\n"
}

// TestNestedMultipartPartIDs: sync structure and body parse agree on
// BODYSTRUCTURE paths, unnamed inline images are recorded, and part
// downloads return the right bytes.
func TestNestedMultipartPartIDs(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	settings := p6Settings(t, fake)
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	ctx := context.Background()
	uid := fake.Append("INBOX", nestedMail())

	result, err := g.Sync(ctx, settings, fake.Pass, nil)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	var synced []mail.Attachment
	for _, folder := range result.Folders {
		if folder.Folder.Name == "INBOX" && len(folder.New) == 1 {
			synced = folder.New[0].Attachments
		}
	}
	want := map[string]string{"2.2": "inline.png", "2.3": "inline.gif", "3": "report.pdf"}
	if len(synced) != len(want) {
		t.Fatalf("structure attachments = %+v, want %v", synced, want)
	}
	for _, att := range synced {
		if want[att.PartID] != att.Filename {
			t.Fatalf("structure attachment = %+v, want part %q = %q",
				att, att.PartID, want[att.PartID])
		}
	}

	body, fetched, err := g.FetchBody(ctx, settings, fake.Pass, "INBOX", uid)
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if !strings.Contains(body.Text, "plain body") {
		t.Fatalf("nested body = %q", body.Text)
	}
	if len(fetched) != len(want) {
		t.Fatalf("fetched attachments = %+v, want %v (no duplicates)", fetched, want)
	}
	for _, att := range fetched {
		if want[att.PartID] != att.Filename {
			t.Fatalf("fetched attachment = %+v, want %v", att, want)
		}
	}
	for partID, wantBytes := range map[string]string{
		"2.2": "PNGDATA", "2.3": "GIFDATA", "3": "PDFDATA",
	} {
		var buf bytes.Buffer
		_, err := g.FetchAttachment(ctx, settings, fake.Pass,
			"INBOX", uid, partID, "base64", &buf)
		data := buf.Bytes()
		if err != nil || string(data) != wantBytes {
			t.Fatalf("part %s = %q, %v; want %q", partID, data, err, wantBytes)
		}
	}
}

// TestMoveCopyFailureKeepsSource: without MOVE, a failing COPY must
// not mark or expunge the source (the pipelined library fallback did).
func TestMoveCopyFailureKeepsSource(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	fake.SetNoMove(true)
	fake.SetFailCopy(true)
	settings := p6Settings(t, fake)
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	ctx := context.Background()
	uid := fake.Append("INBOX", rawMail("Alice <alice@example.com>", "MoveMe",
		"Mon, 22 Dec 2026 08:00:00 +0800", "body"))
	other := fake.Append("INBOX", rawMail("Bob <bob@example.com>", "OtherDeleted",
		"Mon, 22 Dec 2026 08:00:00 +0800", "body"), `\Deleted`)

	op := mail.RemoteOp{Kind: mail.OpMove, Folder: "INBOX", UID: uid,
		TargetFolder: "Archive"}
	outcomes, err := g.ApplyOps(ctx, settings, fake.Pass, []mail.RemoteOp{op})
	if err != nil {
		t.Fatalf("ApplyOps: %v", err)
	}
	if len(outcomes) != 1 || outcomes[0].Status != mail.OpFailed {
		t.Fatalf("copy-failure outcome = %+v, want failed", outcomes)
	}
	inbox := fake.FolderMsgs("INBOX")
	if len(inbox) != 2 || len(fake.FolderMsgs("Archive")) != 0 {
		t.Fatalf("after failed COPY inbox=%d archive=%d, want 2/0",
			len(inbox), len(fake.FolderMsgs("Archive")))
	}
	for _, m := range inbox {
		if m.UID == uid {
			for _, flag := range m.Flags {
				if flag == `\Deleted` {
					t.Fatal("source marked \\Deleted after failed COPY")
				}
			}
		}
	}

	// COPY works again: the move lands, and UID EXPUNGE removes only
	// the moved message — the other \\Deleted mail survives.
	fake.SetFailCopy(false)
	outcomes, err = g.ApplyOps(ctx, settings, fake.Pass, []mail.RemoteOp{op})
	if err != nil || outcomes[0].Status != mail.OpApplied {
		t.Fatalf("retry outcome = %+v, %v", outcomes, err)
	}
	inbox = fake.FolderMsgs("INBOX")
	if len(inbox) != 1 || inbox[0].UID != other ||
		len(fake.FolderMsgs("Archive")) != 1 {
		t.Fatalf("after move inbox=%+v archive=%d", inbox, len(fake.FolderMsgs("Archive")))
	}
}

// TestNoUIDPlusRefusesBareExpunge: purge, draft deletion and the move
// fallback all refuse without UIDPLUS, leaving every message —
// including other clients' \Deleted mail — untouched.
func TestNoUIDPlusRefusesBareExpunge(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	fake.SetNoUIDPlus(true)
	fake.SetNoMove(true)
	settings := p6Settings(t, fake)
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	ctx := context.Background()
	trashUID := fake.Append("Trash", rawMail("Alice <alice@example.com>", "PurgeMe",
		"Mon, 22 Dec 2026 08:00:00 +0800", "body"))
	fake.Append("Trash", rawMail("Bob <bob@example.com>", "OtherDeleted",
		"Mon, 22 Dec 2026 08:00:00 +0800", "body"), `\Deleted`)
	draftUID := fake.Append("Drafts", rawMail("Me <user@example.com>", "Draft",
		"Mon, 22 Dec 2026 08:00:00 +0800", "body"), `\Draft`)
	inboxUID := fake.Append("INBOX", rawMail("Alice <alice@example.com>", "MoveMe",
		"Mon, 22 Dec 2026 08:00:00 +0800", "body"))

	outcomes, err := g.ApplyOps(ctx, settings, fake.Pass, []mail.RemoteOp{
		{Kind: mail.OpPurge, Folder: "Trash", UID: trashUID},
		{Kind: mail.OpMove, Folder: "INBOX", UID: inboxUID, TargetFolder: "Archive"},
	})
	if err != nil {
		t.Fatalf("ApplyOps: %v", err)
	}
	for i, outcome := range outcomes {
		if outcome.Status != mail.OpConflict ||
			!strings.Contains(outcome.Err, "UIDPLUS") {
			t.Fatalf("outcome %d = %+v, want UIDPLUS conflict", i, outcome)
		}
	}
	if err := g.DeleteMessage(ctx, settings, fake.Pass, "Drafts", draftUID); err == nil ||
		!strings.Contains(err.Error(), "UIDPLUS") {
		t.Fatalf("DeleteMessage without UIDPLUS = %v, want UIDPLUS error", err)
	}
	if len(fake.FolderMsgs("Trash")) != 2 ||
		len(fake.FolderMsgs("Drafts")) != 1 ||
		len(fake.FolderMsgs("INBOX")) != 1 ||
		len(fake.FolderMsgs("Archive")) != 0 {
		t.Fatalf("mail moved despite refusal: trash=%d drafts=%d inbox=%d archive=%d",
			len(fake.FolderMsgs("Trash")), len(fake.FolderMsgs("Drafts")),
			len(fake.FolderMsgs("INBOX")), len(fake.FolderMsgs("Archive")))
	}
	for _, m := range fake.FolderMsgs("Trash") {
		if m.UID == trashUID {
			for _, flag := range m.Flags {
				if flag == `\Deleted` {
					t.Fatal("purge target marked \\Deleted despite refusal")
				}
			}
		}
	}
}

// TestWatchWithoutIdle: no IDLE capability reports ErrIdleUnsupported
// so the caller polls instead of busy-looping on a dead watch.
func TestWatchWithoutIdle(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	fake.SetNoIdle(true)
	settings := p6Settings(t, fake)
	g := &Generic{Timeout: 10 * time.Second, TLSConfig: clientTLS}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := g.Watch(ctx, settings, fake.Pass, nil); !errors.Is(err, ErrIdleUnsupported) {
		t.Fatalf("Watch without IDLE = %v, want ErrIdleUnsupported", err)
	}
}
