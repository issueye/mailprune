package mailbox

import (
	"fmt"
	"time"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/store"
)

// Notification is one new-mail alert for the UI layer to present
// (system notification + in-window banner). Quiet means badge/banner
// only, no popup (quiet hours).
type Notification struct {
	AccountID int64
	Email     string
	Title     string
	Body      string
	Count     int
	Quiet     bool
}

// NotifyPrefs is the notification switch and quiet-hours window.
type NotifyPrefs struct {
	Enabled    bool
	QuietHours bool
	QuietStart int // local hour, inclusive
	QuietEnd   int // local hour, exclusive
}

// inQuietHours reports whether hour falls in [start, end), wrapping
// midnight when start > end (22 → 8).
func inQuietHours(hour, start, end int) bool {
	if start == end {
		return false
	}
	if start < end {
		return hour >= start && hour < end
	}
	return hour >= start || hour < end
}

// newMailNotification decides whether one sync outcome warrants an
// alert: only inbox mail, only unseen, and only when the folder had
// already completed a sync before this round. "Already synced" is
// judged by the folder's sync history, not by MaxUID: an inbox that
// was synced empty and then receives its first message notifies,
// while a first-ever sync (history) and a UIDValidity rebuild
// (every UID is "new" again) never storm.
func newMailNotification(account store.Account, cursors map[string]mail.FolderCursor,
	result mail.SyncResult, prefs NotifyPrefs, now time.Time) (Notification, bool) {
	if !prefs.Enabled {
		return Notification{}, false
	}
	var fresh []mail.Message
	for _, fs := range result.Folders {
		if fs.Folder.Special != mail.SpecialInbox || fs.Backfill {
			continue
		}
		cursor, known := cursors[fs.Folder.Name]
		if !known || !cursor.Synced {
			continue // first sync of this folder: history, not news
		}
		if cursor.UIDValidity != 0 && fs.UIDValidity != 0 &&
			cursor.UIDValidity != fs.UIDValidity {
			continue // folder rebuilt: a re-sync, not new mail
		}
		for _, m := range fs.New {
			if m.Seen {
				continue
			}
			if cursor.MaxUID > 0 && m.UID <= cursor.MaxUID {
				continue // not an arrival past the known frontier
			}
			fresh = append(fresh, m)
		}
	}
	if len(fresh) == 0 {
		return Notification{}, false
	}
	first := fresh[0]
	from := first.FromName
	if from == "" {
		from = first.FromAddr
	}
	n := Notification{
		AccountID: account.ID,
		Email:     account.Settings.Email,
		Count:     len(fresh),
		Quiet: prefs.QuietHours &&
			inQuietHours(now.Hour(), prefs.QuietStart, prefs.QuietEnd),
	}
	if len(fresh) == 1 {
		n.Title = "新邮件 · " + account.Settings.Email
		n.Body = fmt.Sprintf("%s：%s", from, first.Subject)
	} else {
		n.Title = fmt.Sprintf("%d 封新邮件 · %s", len(fresh), account.Settings.Email)
		n.Body = fmt.Sprintf("%s：%s 等", from, first.Subject)
	}
	return n, true
}

// notifyNewMail fires the UI callback when the sync brought new inbox
// mail. The callback must not block the sync worker.
func (s *Service) notifyNewMail(account store.Account,
	cursors map[string]mail.FolderCursor, result mail.SyncResult) {
	if s.OnNotify == nil {
		return
	}
	if n, ok := newMailNotification(account, cursors, result,
		s.NotifyPrefs, time.Now()); ok {
		s.OnNotify(n)
	}
}
