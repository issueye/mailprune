package provider

import (
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/learningdog1/mailprune/internal/mail"
)

func TestPresetsAndEmailMatch(t *testing.T) {
	cases := map[string]string{
		"a@gmail.com": "gmail", "a@outlook.com": "outlook", "a@qq.com": "qq",
		"a@163.com": "163", "a@126.com": "126", "a@icloud.com": "icloud",
	}
	for email, kind := range cases {
		preset, ok := PresetForEmail(email)
		if !ok || preset.Kind != kind {
			t.Errorf("%s: got %q ok=%v, want %s", email, preset.Kind, ok, kind)
		}
		if preset.IMAPHost == "" || preset.SMTPHost == "" || preset.SecretHint == "" {
			t.Errorf("%s preset incomplete: %+v", kind, preset)
		}
	}
	if _, ok := PresetForEmail("a@company.example"); ok {
		t.Error("unknown domain should not match a preset")
	}
	manual, ok := PresetByKind(ManualKind)
	if !ok || manual.IMAPHost != "" {
		t.Errorf("manual preset = %+v ok=%v", manual, ok)
	}
}

func TestSpecialUseMapping(t *testing.T) {
	cases := []struct {
		data *imap.ListData
		want mail.SpecialUse
	}{
		{&imap.ListData{Mailbox: "INBOX", Delim: '/'}, mail.SpecialInbox},
		{&imap.ListData{Mailbox: "[Gmail]/已发送邮件", Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrSent}}, mail.SpecialSent},
		{&imap.ListData{Mailbox: "Sent Messages", Delim: '/'}, mail.SpecialSent},
		{&imap.ListData{Mailbox: "草稿箱", Delim: '/'}, mail.SpecialDrafts},
		{&imap.ListData{Mailbox: "Deleted Messages", Delim: '/'}, mail.SpecialTrash},
		{&imap.ListData{Mailbox: "Junk", Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrJunk}}, mail.SpecialJunk},
		{&imap.ListData{Mailbox: "项目/2026", Delim: '/'}, mail.SpecialNone},
	}
	for _, tc := range cases {
		if got, _ := specialUse(tc.data, ""); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.data.Mailbox, got, tc.want)
		}
	}
}
