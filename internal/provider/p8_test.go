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
)

// TestFetchBodyOversizedPartWise: a message past the whole-message
// cap is read part-wise — text and attachment metadata land, the
// attachment bytes are never pulled for the body.
func TestFetchBodyOversizedPartWise(t *testing.T) {
	fake, clientTLS := fakemail.NewIMAP(t, false)
	settings := p6Settings(t, fake)
	g := &Generic{Timeout: 30 * time.Second, TLSConfig: clientTLS}
	// ~33MB of attachment (base64 inflates it further).
	big := base64.StdEncoding.EncodeToString(make([]byte, 25<<20))
	raw := "From: Alice <alice@example.com>\r\nTo: user@example.com\r\n" +
		"Subject: big\r\nDate: Mon, 22 Dec 2026 08:00:00 +0800\r\n" +
		"Message-Id: <big@example.com>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"b\"\r\n\r\n" +
		"--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" +
		"small text in a huge message\r\n" +
		"--b\r\nContent-Type: application/octet-stream; name=\"big.bin\"\r\n" +
		"Content-Disposition: attachment; filename=\"big.bin\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + big + "\r\n--b--\r\n"
	if len(raw) <= MaxWholeMessageBytes {
		t.Fatalf("fixture %d bytes, want over cap %d", len(raw), MaxWholeMessageBytes)
	}
	uid := fake.Append("INBOX", raw)
	body, attachments, err := g.FetchBody(context.Background(), settings,
		fake.Pass, "INBOX", uid)
	if err != nil {
		t.Fatalf("FetchBody oversized: %v", err)
	}
	if !strings.Contains(body.Text, "small text in a huge message") {
		t.Fatalf("body = %q", body.Text)
	}
	if len(attachments) != 1 || attachments[0].Filename != "big.bin" ||
		attachments[0].PartID != "2" {
		t.Fatalf("attachments = %+v", attachments)
	}
}

// genReader produces n bytes without allocating them.
type genReader struct{ remaining int64 }

func (g *genReader) Read(p []byte) (int, error) {
	if g.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > g.remaining {
		n = g.remaining
	}
	for i := range p[:n] {
		p[i] = 'A'
	}
	g.remaining -= n
	return int(n), nil
}

// TestDecodePartCap: streaming decode enforces the attachment cap
// with an explicit error instead of unbounded output.
func TestDecodePartCap(t *testing.T) {
	var buf bytes.Buffer
	_, err := decodePartTo(&buf, &genReader{remaining: MaxAttachmentBytes + 1}, "binary")
	if err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("err = %v, want explicit cap error", err)
	}
	// Base64 with CRLF wrapping decodes streaming.
	encoded := base64.StdEncoding.EncodeToString([]byte("hello world"))
	wrapped := encoded[:4] + "\r\n" + encoded[4:] + "\r\n"
	buf.Reset()
	n, err := decodePartTo(&buf, strings.NewReader(wrapped), "base64")
	if err != nil || buf.String() != "hello world" || n != 11 {
		t.Fatalf("decoded = %q n=%d err=%v", buf.String(), n, err)
	}
}

// TestIsConnectionErrorClassification pins the offline classifier
// the queues rely on.
func TestIsConnectionErrorClassification(t *testing.T) {
	for _, err := range []error{
		errors.New("IMAP 连接失败: dial tcp: connection refused"),
		errors.New("read: connection reset by peer"),
		errors.New("dial tcp: i/o timeout"),
		context.DeadlineExceeded,
	} {
		if !IsConnectionError(err) {
			t.Fatalf("%v not classified as connection", err)
		}
	}
	for _, err := range []error{
		errors.New("IMAP 登录失败: bad credentials"),
		errors.New("目标文件夹不存在"),
		nil,
	} {
		if IsConnectionError(err) {
			t.Fatalf("%v misclassified as connection", err)
		}
	}
}
