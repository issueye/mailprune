// Package ui is the desktop shell: three-pane mail reading (account
// switcher + folders, message list, detail) per docs/06-ui-design.md.
// It talks only to the mailbox service.
package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo"
	gui "github.com/egoist/mygo/ui"
	components "github.com/oneo-me/onevra/source/components"
	onetheme "github.com/oneo-me/onevra/source/theme"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/config"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/mailbox"
)

type uiState struct {
	app *app.App
	win *mygo.Window
	// badgeFn overrides the dock/taskbar badge setter in tests.
	badgeFn func(int)
	// refreshPending coalesces background state-change refreshes
	// (sync rounds can land in bursts during partial backfill).
	refreshPending bool

	dark    bool
	loaded  bool
	loadErr string

	accounts []mailbox.AccountView
	// viewAccountID 0 is the unified view across accounts.
	viewAccountID int64
	switcherOpen  bool
	folders       []mailbox.Folder
	selectedSpec  mail.SpecialUse
	selectedFold  int64
	messages      []mailbox.Message
	// listLimit grows by pageSize on 加载更多; reset on view change.
	listLimit     int
	selectedMsg   int64
	detail        *mailbox.Message
	detailOpen    bool // narrow window: detail replaces list
	search        string
	searchApplied string
	filterAttach  bool
	filterDays    int // 0 all, else last N days
	bodyLoading   bool
	preview       map[int64]*gui.Bitmap
	syncing       bool
	note          string

	pendingDelete int64

	// Offline write-back (P4).
	showPending      bool
	pendingOps       []mailbox.PendingOp
	multiSelect      bool
	checked          map[int64]bool
	confirmMsgDelete int64
	moveTargets      []mailbox.Folder
	moveTargetsFor   int64

	// Compose panel + drafts/outbox (P3).
	composeOpen    bool
	cDraftID       int64
	cAccountID     int64
	cFromEmail     string
	cTo, cCc, cBcc string
	cSubject       string
	cBody          string
	cInReplyTo     string
	cReferences    string
	cAttachments   []mailbox.DraftAttachment
	cAttachPath    string
	cErr           string
	cSnapshot      string
	cDirtySince    time.Time
	// Send/save re-entrancy guards: cSending spans click → panel
	// close (double-click cannot queue twice), cSaving spans one
	// autosave round-trip so a second save waits for the draft ID
	// instead of creating a duplicate draft. cGen invalidates
	// in-flight applies when the panel is reopened for another mail.
	cSending       bool
	cSaving        bool
	cSaveAgain     bool
	cSaveAnnounce  bool
	cSendAfterSave bool
	cGen           int
	drafts         []mailbox.Draft
	outbox         []mailbox.OutboxItem
	showOutbox     bool
	confirmRetry   int64

	// Add-account form.
	showForm          bool
	presetName        string
	appliedPreset     string
	email             string
	displayName       string
	secret            string
	showSecret        bool
	imapHost          string
	imapPort          string
	imapSecurity      mail.Security
	smtpHost          string
	smtpPort          string
	smtpSecurity      mail.Security
	authKind          mail.AuthKind
	busy              bool
	oauthClientID     string
	oauthClientSecret string
	// reauthSecret is typed in account management when an OAuth
	// account needs re-authorization with a client_secret.
	reauthSecret string
	notifyBanner string
	formErr      string
	formOK       string
	formFolders  []mail.Folder
}

func newUIState(a *app.App) *uiState {
	s := &uiState{app: a, presetName: "Gmail", imapPort: "993", smtpPort: "465",
		selectedSpec: mail.SpecialInbox, listLimit: pageSize}
	s.applyPreset("Gmail")
	// New-mail alerts: system notification (unless quiet hours) plus an
	// in-window banner and the unread badge, always.
	a.Mailbox.OnNotify = func(n mailbox.Notification) {
		apply := func() {
			s.notifyBanner = n.Title + " — " + n.Body
			s.refresh() // also updates the unread badge
		}
		if s.win != nil {
			s.win.Update(apply)
			if !n.Quiet {
				_ = mygo.NewNotification(mygo.NotificationOptions{
					ID:    fmt.Sprintf("mail-%d", n.AccountID),
					Title: n.Title, Body: n.Body,
				}).Show()
			}
		} else {
			apply()
		}
	}
	// Background body backfill landed: refresh snippets in place.
	a.Mailbox.OnBodiesBackfilled = func(accountID int64) {
		s.scheduleRefresh()
	}
	// Background sync/op/outbox changes (new mail even with
	// notifications off, flags/deletions from other clients,
	// status flips) refresh the list, folders and badge without
	// waiting for a manual action.
	a.Mailbox.OnStateChanged = func(accountID int64) {
		s.scheduleRefresh()
	}
	s.refresh()
	return s
}

// pageSize is the message-list page; 加载更多 grows the limit.
const pageSize = 200

// scheduleRefresh coalesces background refresh requests onto the
// UI thread: the first request arms a short timer, bursts (partial
// sync rounds, backfill) collapse into one reload. All uiState
// access stays on the UI thread via win.Update.
func (s *uiState) scheduleRefresh() {
	if s.win == nil {
		s.refresh()
		return
	}
	s.win.Update(func() {
		if s.refreshPending {
			return
		}
		s.refreshPending = true
		go func() {
			time.Sleep(250 * time.Millisecond)
			s.win.Update(func() {
				s.refreshPending = false
				s.refresh()
			})
		}()
	})
}

// updateBadge pushes the total inbox unread to the dock/taskbar
// badge. Called from every refresh, so startup, reading, deleting
// and background sync all keep it current.
func (s *uiState) updateBadge() {
	if s.badgeFn != nil {
		s.badgeFn(s.totalUnread())
		return
	}
	if s.win != nil {
		mygo.App.SetBadgeCount(s.totalUnread())
	}
}

// refresh reloads accounts/folders/messages from the local store,
// preserving the selected message when it still exists.
func (s *uiState) refresh() {
	defer s.updateBadge()
	ctx := context.Background()
	accounts, err := s.app.Mailbox.Accounts(ctx)
	s.loaded = true
	if err != nil {
		s.loadErr = err.Error()
		return
	}
	s.loadErr = ""
	s.accounts = accounts
	if s.viewAccountID != 0 && s.accountView(s.viewAccountID) == nil {
		s.viewAccountID = 0
	}
	folders, err := s.app.Mailbox.Folders(ctx, s.viewAccountID)
	if err != nil {
		s.loadErr = err.Error()
		return
	}
	s.folders = folders
	if s.viewAccountID != 0 {
		found := false
		for _, f := range folders {
			if f.ID == s.selectedFold {
				found = true
			}
		}
		if !found {
			s.selectedFold = 0
			for _, f := range folders {
				if f.Folder.Special == mail.SpecialInbox {
					s.selectedFold = f.ID
					break
				}
			}
			if s.selectedFold == 0 && len(folders) > 0 {
				s.selectedFold = folders[0].ID
			}
		}
	}
	var messages []mailbox.Message
	if strings.TrimSpace(s.searchApplied) != "" {
		query := mailbox.SearchQuery{
			Text: s.searchApplied, AccountID: s.viewAccountID,
			HasAttachments: s.filterAttach, Limit: s.pageLimit(),
		}
		if s.viewAccountID == 0 {
			query.Special = s.selectedSpec
		} else {
			query.FolderID = s.selectedFold
		}
		if s.filterDays > 0 {
			query.FromMs = time.Now().AddDate(0, 0, -s.filterDays).UnixMilli()
		}
		messages, err = s.app.Mailbox.Search(ctx, query)
	} else {
		messages, err = s.app.Mailbox.MessagesPage(ctx, s.viewAccountID, s.selectedFold, s.selectedSpec, s.pageLimit(), 0)
	}
	if err != nil {
		s.loadErr = err.Error()
		return
	}
	if drafts, err := s.app.Mailbox.Drafts(ctx, s.viewAccountID); err == nil {
		s.drafts = drafts
	}
	if outbox, err := s.app.Mailbox.Outbox(ctx, s.viewAccountID); err == nil {
		s.outbox = outbox
	}
	if ops, err := s.app.Mailbox.PendingOps(ctx, s.viewAccountID); err == nil {
		s.pendingOps = ops
	}
	// A local draft APPENDed to Drafts syncs back as a message; hide
	// that copy so the draft appears once (as the editable local row).
	// Tombstoned copies (deleted locally, remote delete still owed)
	// hide the same way instead of resurfacing as orphan drafts.
	{
		remote := map[[2]int64]bool{}
		for _, d := range s.drafts {
			if d.RemoteUID != 0 {
				remote[[2]int64{d.AccountID, int64(d.RemoteUID)}] = true
			}
		}
		if tombs, err := s.app.Mailbox.DraftTombstones(ctx, s.viewAccountID); err == nil {
			for _, tomb := range tombs {
				remote[[2]int64{tomb.AccountID, int64(tomb.UID)}] = true
			}
		}
		filtered := messages[:0]
		for _, m := range messages {
			if m.FolderSpecial == mail.SpecialDrafts &&
				remote[[2]int64{m.AccountID, int64(m.Message.UID)}] {
				continue
			}
			filtered = append(filtered, m)
		}
		messages = filtered
	}
	s.messages = messages
	keep := false
	for _, m := range messages {
		if m.ID == s.selectedMsg {
			keep = true
		}
	}
	if !keep {
		s.selectedMsg = 0
		s.detail = nil
		if len(messages) > 0 {
			s.selectMessage(messages[0].ID)
		}
	} else if s.detail != nil {
		if fresh, err := s.app.Mailbox.Message(ctx, s.selectedMsg); err == nil {
			s.detail = &fresh
		}
	}
	if s.checked != nil {
		alive := map[int64]bool{}
		for _, m := range s.messages {
			alive[m.ID] = true
		}
		for id := range s.checked {
			if !alive[id] {
				delete(s.checked, id)
			}
		}
	}
	if s.detail != nil && s.moveTargetsFor != s.detail.AccountID {
		if folders, err := s.app.Mailbox.Folders(ctx, s.detail.AccountID); err == nil {
			s.moveTargets = folders
			s.moveTargetsFor = s.detail.AccountID
		}
	}
}

func (s *uiState) accountView(id int64) *mailbox.AccountView {
	for i := range s.accounts {
		if s.accounts[i].Account.ID == id {
			return &s.accounts[i]
		}
	}
	return nil
}

func (s *uiState) pageLimit() int {
	if s.listLimit < pageSize {
		return pageSize
	}
	return s.listLimit
}

func (s *uiState) totalUnread() int {
	n := 0
	for _, a := range s.accounts {
		n += a.Unread
	}
	return n
}

func (s *uiState) selectView(accountID int64) {
	s.listLimit = pageSize
	s.viewAccountID = accountID
	s.switcherOpen = false
	s.checked = map[int64]bool{}
	s.multiSelect = false
	s.showPending = false
	s.selectedSpec = mail.SpecialInbox
	s.selectedFold = 0
	s.selectedMsg = 0
	s.detail = nil
	s.detailOpen = false
	s.refresh()
}

func (s *uiState) selectFolder(f mailbox.Folder) {
	s.listLimit = pageSize
	s.checked = map[int64]bool{}
	s.selectedSpec = f.Folder.Special
	s.selectedFold = f.ID
	s.selectedMsg = 0
	s.detail = nil
	s.detailOpen = false
	s.refresh()
}

func (s *uiState) selectMessage(id int64) {
	s.selectedMsg = id
	m, err := s.app.Mailbox.Message(context.Background(), id)
	if err != nil {
		return
	}
	s.detail = &m
	if m.Message.BodyFetched || s.bodyLoading {
		return
	}
	// Body not landed yet: fetch on open (progressive backfill may
	// already be on it; EnsureBody is idempotent).
	s.bodyLoading = true
	s.runAsync(func() {
		fresh, err := s.app.Mailbox.EnsureBody(context.Background(), id)
		apply := func() {
			s.bodyLoading = false
			if err != nil {
				s.note = "正文拉取失败（离线时已同步邮件仍可读）：" + err.Error()
			} else if s.selectedMsg == id {
				s.detail = &fresh
			}
			s.refresh()
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

// runAsync runs work off the UI thread; in tests (no window) inline.
func (s *uiState) runAsync(work func()) {
	if s.win == nil {
		work()
		return
	}
	go func() {
		work()
		s.win.Update(func() {})
	}()
}

func (s *uiState) syncNow() {
	if s.syncing {
		return
	}
	s.syncing = true
	s.note = "同步中…"
	s.runAsync(func() {
		err := s.app.Mailbox.SyncAll(context.Background())
		apply := func() {
			s.syncing = false
			s.refresh()
			if err != nil {
				s.note = "同步失败：" + err.Error()
				return
			}
			partial, unsynced := false, 0
			for _, v := range s.accounts {
				partial = partial || v.Status.Partial
				unsynced += v.Status.UnsyncedOlder
			}
			switch {
			case unsynced > 0:
				s.note = fmt.Sprintf("已同步最新邮件 · 还有 %d 封更早邮件后台回补中", unsynced)
			case partial:
				s.note = "部分同步，剩余邮件后台继续拉取"
			default:
				s.note = "已同步 · " + time.Now().Format("15:04")
			}
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

func hexColor(hex string) gui.Color {
	var r, g, b int
	_, _ = fmt.Sscanf(hex, "#%02x%02x%02x", &r, &g, &b)
	return gui.RGBA(uint8(r), uint8(g), uint8(b), 1)
}

func folderLabel(f mailbox.Folder, unified bool) string {
	switch f.Folder.Special {
	case mail.SpecialInbox:
		if unified {
			return "统一收件箱"
		}
		return "收件箱"
	case mail.SpecialSent:
		return "已发送"
	case mail.SpecialDrafts:
		return "草稿"
	case mail.SpecialTrash:
		return "垃圾箱"
	case mail.SpecialJunk:
		return "垃圾邮件"
	case mail.SpecialArchive:
		return "归档"
	}
	return f.Folder.Name
}

func folderIcon(f mailbox.Folder) string {
	switch f.Folder.Special {
	case mail.SpecialInbox:
		return "📥"
	case mail.SpecialSent:
		return "📤"
	case mail.SpecialDrafts:
		return "📝"
	case mail.SpecialTrash:
		return "🗑"
	case mail.SpecialJunk:
		return "🚫"
	case mail.SpecialArchive:
		return "🗄"
	}
	return "📁"
}

func fmtTime(ms int64) string {
	if ms == 0 {
		return ""
	}
	t := time.UnixMilli(ms)
	now := time.Now()
	switch {
	case t.Year() == now.Year() && t.YearDay() == now.YearDay():
		return t.Format("15:04")
	case t.Year() == now.Year() && t.YearDay() == now.YearDay()-1:
		return "昨天"
	case t.Year() == now.Year():
		return t.Format("01-02")
	default:
		return t.Format("2006-01-02")
	}
}

func (s *uiState) view(c *gui.Context) {
	c.SetTheme(onetheme.Palette(s.dark))
	t := c.Theme()
	if s.presetName != s.appliedPreset {
		s.applyPreset(s.presetName)
	}
	width, _ := c.Size()
	narrow := width > 0 && width < 900

	gui.Column(c).FillWidth().FillHeight().Background(t.Background).Children(func() {
		s.header(c)
		if s.notifyBanner != "" {
			gui.Row(c).FillWidth().Padding(8, 14).Gap(10).AlignItems(gui.Center).
				Background(t.Background.Mix(t.Accent, 0.14)).Children(func() {
				gui.Text(c, "🔔 "+s.notifyBanner).FontSize(12).Grow(1).SingleLine()
				if components.Button(c, "知道了", components.ButtonSecondary).Clicked() {
					s.notifyBanner = ""
				}
			})
		}
		if s.showForm {
			gui.Scroll(c).Grow(1).FillWidth().Children(func() {
				gui.Column(c).FillWidth().Padding(20).Children(func() {
					s.accountForm(c)
				})
			})
			return
		}
		if !s.loaded {
			gui.Text(c, "正在加载…").TextColor(t.TextMuted).Padding(20)
			return
		}
		if s.loadErr != "" {
			gui.Column(c).Padding(20).Gap(10).Children(func() {
				gui.Text(c, "加载失败："+s.loadErr).TextColor(t.Danger)
				if components.Button(c, "重试", components.ButtonSecondary).Clicked() {
					s.refresh()
				}
			})
			return
		}
		if len(s.accounts) == 0 {
			gui.Column(c).Grow(1).FillWidth().Padding(40).Gap(12).Children(func() {
				gui.Text(c, "还没有账号").FontSize(20).Bold()
				gui.Text(c, "点「添加账号」，选服务商预设，填邮箱与授权码，连接测试通过后保存。邮件只同步到本机。").
					TextColor(t.TextMuted)
				if components.Button(c, "添加账号", components.ButtonPrimary).Clicked() {
					s.showForm = true
				}
			})
			return
		}
		gui.Row(c).Grow(1).FillWidth().Children(func() {
			s.rail(c, narrow)
			if narrow && s.detailOpen && s.detail != nil {
				s.detailPane(c, true)
			} else {
				s.listPane(c, narrow)
				if !narrow {
					s.detailPane(c, false)
				}
			}
		})
		if s.composeOpen {
			s.composePanel(c)
		}
		if s.note != "" {
			gui.Text(c, s.note).FontSize(11).TextColor(t.TextMuted).Padding(6, 14)
		}
	})
}

func (s *uiState) header(c *gui.Context) {
	t := c.Theme()
	gui.Row(c).FillWidth().AlignItems(gui.Center).Gap(10).Padding(10, 14).
		Background(t.Surface).Children(func() {
		gui.Box(c).Size(28, 28).Radius(8).Center().Background(t.Accent).Children(func() {
			gui.Text(c, "M").Bold().TextColor(t.AccentText)
		})
		gui.Column(c).Gap(0).Children(func() {
			gui.Text(c, "MailPrune").FontSize(15).Bold()
			gui.Text(c, "本地邮箱 · 数据不出本机").FontSize(11).TextColor(t.TextMuted)
		})
		gui.Spacer(c)
		placeholder := "搜索全部账号"
		if s.viewAccountID != 0 {
			if v := s.accountView(s.viewAccountID); v != nil {
				placeholder = "搜索 " + v.Account.Settings.Email
			}
		}
		components.TextBox(c, &s.search, components.TextBoxOptions{}).
			Width(220).Placeholder(placeholder)
		if components.Button(c, "搜索", components.ButtonSecondary).Clicked() {
			s.listLimit = pageSize
			s.searchApplied = strings.TrimSpace(s.search)
			s.selectedMsg = 0
			s.detail = nil
			s.refresh()
		}
		if s.searchApplied != "" {
			if components.Button(c, "清除", components.ButtonSecondary).Clicked() {
				s.listLimit = pageSize
				s.search, s.searchApplied = "", ""
				s.refresh()
			}
		}
		syncLabel := "↻ 同步"
		if s.syncing {
			syncLabel = "同步中…"
		}
		if components.Button(c, syncLabel, components.ButtonSecondary).Clicked() {
			s.syncNow()
		}
		notifyLabel := "🔔 通知开"
		if !s.app.Mailbox.NotifyPrefs.Enabled {
			notifyLabel = "🔕 通知关"
		}
		if components.Button(c, notifyLabel, components.ButtonSecondary).Clicked() {
			s.toggleNotifications()
		}
		quietLabel := "🌙 勿扰开"
		if !s.app.Mailbox.NotifyPrefs.QuietHours {
			quietLabel = "🌙 勿扰关"
		}
		if components.Button(c, quietLabel, components.ButtonSecondary).Clicked() {
			s.toggleQuietHours()
		}
		themeLabel := "深色"
		if s.dark {
			themeLabel = "浅色"
		}
		if components.Button(c, themeLabel, components.ButtonSecondary).Clicked() {
			s.dark = !s.dark
		}
		if components.Button(c, "✎ 写邮件", components.ButtonPrimary).Clicked() {
			if len(s.accounts) == 0 {
				s.note = "先添加账号再写邮件"
			} else {
				s.openCompose(mailbox.DraftInput{AccountID: s.defaultComposeAccount()})
			}
		}
	})
}

// rail is the left column: account switcher, folders, sync status.
func (s *uiState) rail(c *gui.Context, narrow bool) {
	t := c.Theme()
	railWidth := float32(210)
	if narrow {
		railWidth = 64
	}
	gui.Column(c).Width(railWidth).FillHeight().Padding(12, 10).Gap(6).
		Background(t.Background).Children(func() {
		s.accountCard(c, narrow)
		if s.switcherOpen && !narrow {
			s.switcher(c)
		}
		for _, f := range s.folders {
			s.folderRow(c, f, narrow)
		}
		s.outboxRow(c, narrow)
		s.pendingRow(c, narrow)
		gui.Spacer(c)
		if !narrow {
			gui.Column(c).Gap(2).Padding(8).Children(func() {
				gui.Text(c, s.syncStatusLine()).FontSize(11).TextColor(t.TextMuted)
				gui.Text(c, "凭据加密存于本机").FontSize(11).TextColor(t.TextMuted)
			})
		}
	})
}

func (s *uiState) syncStatusLine() string {
	if s.viewAccountID == 0 {
		return fmt.Sprintf("● %d 个账号后台同步", len(s.accounts))
	}
	v := s.accountView(s.viewAccountID)
	if v == nil {
		return ""
	}
	switch v.Status.State {
	case mailbox.SyncOK:
		if v.Status.UnsyncedOlder > 0 {
			return fmt.Sprintf("● 已同步 · 还有 %d 封更早邮件回补中", v.Status.UnsyncedOlder)
		}
		if v.Status.Partial {
			return "● 部分同步，继续拉取中…"
		}
		return "● 已同步 · " + fmtTime(v.Status.LastSyncAt)
	case mailbox.SyncRunning:
		return "● 同步中…"
	case mailbox.SyncFailed:
		return "● 同步失败：" + v.Status.Err
	default:
		return "● 未同步，点右上同步"
	}
}

func avatar(c *gui.Context, label, color string, size float32) {
	gui.Box(c).Size(size, size).Radius(size / 2).Center().Background(hexColor(color)).
		Children(func() {
			gui.Text(c, label).Bold().TextColor(gui.RGBA(255, 255, 255, 1))
		})
}

func (s *uiState) accountCard(c *gui.Context, narrow bool) {
	t := c.Theme()
	row := gui.Row(c).Key("account-card").FillWidth().Padding(8).Radius(10).Gap(9).
		AlignItems(gui.Center).Focusable().Cursor(gui.CursorPointer)
	if row.Hovered() || s.switcherOpen {
		row.Background(t.Surface)
	}
	row.Children(func() {
		if s.viewAccountID == 0 {
			avatar(c, "∑", "#8a6d3b", 32)
			if !narrow {
				gui.Column(c).Grow(1).Gap(0).Children(func() {
					gui.Text(c, "统一收件箱").Bold().SingleLine()
					gui.Text(c, fmt.Sprintf("%d 个账号 · 未读 %d", len(s.accounts), s.totalUnread())).
						FontSize(11).TextColor(t.TextMuted).SingleLine()
				})
				gui.Text(c, "▾").TextColor(t.TextMuted)
			}
		} else if v := s.accountView(s.viewAccountID); v != nil {
			name := v.Account.Settings.DisplayName
			if name == "" {
				name = v.Account.Settings.Email
			}
			avatar(c, strings.ToUpper(name[:1]), v.Color, 32)
			if !narrow {
				gui.Column(c).Grow(1).Gap(0).Children(func() {
					gui.Text(c, name).Bold().SingleLine()
					gui.Text(c, v.Account.Settings.Email).FontSize(11).
						TextColor(t.TextMuted).SingleLine()
				})
				gui.Text(c, "▾").TextColor(t.TextMuted)
			}
		}
	})
	if row.Clicked() {
		if narrow {
			// Narrow rail has no room for the dropdown; cycle views.
			s.cycleView()
		} else {
			s.switcherOpen = !s.switcherOpen
		}
	}
}

func (s *uiState) cycleView() {
	ids := []int64{0}
	for _, a := range s.accounts {
		ids = append(ids, a.Account.ID)
	}
	for i, id := range ids {
		if id == s.viewAccountID {
			s.selectView(ids[(i+1)%len(ids)])
			return
		}
	}
	s.selectView(0)
}

func (s *uiState) switcher(c *gui.Context) {
	t := c.Theme()
	gui.Column(c).FillWidth().Padding(6).Radius(12).Gap(2).Background(t.Surface).
		Border(1, t.Border).Children(func() {
		s.switcherRow(c, 0, "∑", "#8a6d3b", "统一收件箱", "全部账号聚合", s.totalUnread())
		for _, v := range s.accounts {
			name := v.Account.Settings.DisplayName
			if name == "" {
				name = v.Account.Settings.Email
			}
			status := "未同步"
			switch v.Status.State {
			case mailbox.SyncOK:
				status = "已同步 · " + fmtTime(v.Status.LastSyncAt)
			case mailbox.SyncRunning:
				status = "同步中…"
			case mailbox.SyncFailed:
				status = "同步失败"
				if v.Status.NeedsReauth {
					status = "OAuth 授权失效，需重新授权"
				}
			}
			s.switcherRow(c, v.Account.ID, strings.ToUpper(name[:1]), v.Color,
				v.Account.Settings.Email, status, v.Unread)
		}
		gui.Row(c).FillWidth().Gap(6).Padding(6, 2).Children(func() {
			if components.Button(c, "＋ 添加账号", components.ButtonSecondary).Clicked() {
				s.switcherOpen = false
				s.showForm = true
				s.showSecret = false
			}
			if components.Button(c, "⚙ 账号管理", components.ButtonSecondary).Clicked() {
				s.note = "在下方列表删除账号（二次确认）"
				s.switcherOpen = false
				s.showForm = false
				s.pendingDelete = -1 // show management rows in list pane
			}
		})
	})
}

func (s *uiState) switcherRow(c *gui.Context, id int64, glyph, color, title, sub string, unread int) {
	t := c.Theme()
	row := gui.Row(c).Key(fmt.Sprintf("switch-%d", id)).FillWidth().Padding(7, 8).
		Radius(8).Gap(9).AlignItems(gui.Center).Focusable().Cursor(gui.CursorPointer)
	if s.viewAccountID == id {
		row.Background(t.Background.Mix(t.Accent, 0.12))
	} else if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		avatar(c, glyph, color, 28)
		gui.Column(c).Grow(1).Gap(0).Children(func() {
			gui.Text(c, title).FontSize(12).Bold().SingleLine()
			gui.Text(c, sub).FontSize(11).TextColor(t.TextMuted).SingleLine()
		})
		if unread > 0 {
			gui.Box(c).Padding(1, 7).Radius(9).Background(t.Accent).Children(func() {
				gui.Text(c, strconv.Itoa(unread)).FontSize(10).Bold().TextColor(t.AccentText)
			})
		}
	})
	if row.Clicked() {
		s.pendingDelete = 0
		s.selectView(id)
	}
}

func (s *uiState) folderRow(c *gui.Context, f mailbox.Folder, narrow bool) {
	t := c.Theme()
	selected := false
	if s.viewAccountID == 0 {
		selected = f.Folder.Special == s.selectedSpec
	} else {
		selected = f.ID == s.selectedFold
	}
	key := fmt.Sprintf("folder-%d-%s", f.ID, f.Folder.Special)
	row := gui.Row(c).Key(key).FillWidth().Padding(7, 10).Radius(8).Gap(9).
		AlignItems(gui.Center).Focusable().Cursor(gui.CursorPointer)
	if selected {
		row.Background(t.Background.Mix(t.Accent, 0.12))
	} else if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		gui.Text(c, folderIcon(f))
		if !narrow {
			label := gui.Text(c, folderLabel(f, s.viewAccountID == 0)).Grow(1).SingleLine()
			if selected {
				label.Bold()
			}
			if f.Unread > 0 {
				gui.Box(c).Padding(1, 7).Radius(9).Background(t.Accent).Children(func() {
					gui.Text(c, strconv.Itoa(f.Unread)).FontSize(10).Bold().TextColor(t.AccentText)
				})
			} else if f.Folder.Special == mail.SpecialDrafts && f.Total > 0 {
				gui.Text(c, strconv.Itoa(f.Total)).FontSize(11).TextColor(t.TextMuted)
			}
		}
	})
	if row.Clicked() {
		s.pendingDelete = 0
		s.showOutbox = false
		s.showPending = false
		s.selectFolder(f)
	}
}

// listPane is the middle column: folder title + message rows.
func (s *uiState) listPane(c *gui.Context, narrow bool) {
	t := c.Theme()
	title := "收件箱"
	for _, f := range s.folders {
		if s.viewAccountID == 0 && f.Folder.Special == s.selectedSpec {
			title = folderLabel(f, true)
		}
		if s.viewAccountID != 0 && f.ID == s.selectedFold {
			title = folderLabel(f, false)
		}
	}
	col := gui.Column(c).FillHeight().Background(t.Surface)
	if narrow {
		col.Grow(1)
	} else {
		col.Width(330)
	}
	col.Children(func() {
		if s.searchApplied != "" {
			title = "搜索：" + s.searchApplied
		}
		if s.showOutbox {
			title = "发件箱"
		}
		if s.showPending {
			title = "待同步"
		}
		gui.Row(c).FillWidth().Padding(14, 16, 8, 16).Gap(8).AlignItems(gui.Center).Children(func() {
			gui.Text(c, title).FontSize(17).Bold().SingleLine()
			count := len(s.messages)
			if s.showOutbox {
				count = len(s.outbox)
			}
			if s.showPending {
				count = len(s.pendingOps)
			}
			countLabel := fmt.Sprintf("%d 封", count)
			if total := s.selectedFolderTotal(); total > count && !s.showOutbox && !s.showPending {
				countLabel = fmt.Sprintf("已加载 %d / 共 %d 封", count, total)
			}
			gui.Text(c, countLabel).
				FontSize(11).TextColor(t.TextMuted)
			gui.Spacer(c)
			if !s.showOutbox && !s.showPending && s.pendingDelete == 0 {
				multiLabel := "多选"
				if s.multiSelect {
					multiLabel = "退出多选"
				}
				if components.Button(c, multiLabel, components.ButtonSecondary).Clicked() {
					s.multiSelect = !s.multiSelect
					s.checked = map[int64]bool{}
				}
			}
		})
		if s.multiSelect && !s.showOutbox && !s.showPending {
			s.bulkBar(c)
		}
		if s.searchApplied != "" {
			s.searchFilters(c)
		}
		if s.pendingDelete != 0 {
			s.accountManagement(c)
			return
		}
		if s.showOutbox {
			s.outboxPane(c)
			return
		}
		if s.showPending {
			s.pendingPane(c)
			return
		}
		if s.isDraftsView() && len(s.drafts) > 0 {
			s.draftRows(c)
		}
		messages := s.messages
		if len(messages) == 0 {
			gui.Column(c).Padding(20, 16).Gap(6).Children(func() {
				if s.searchApplied != "" {
					gui.Text(c, "没有匹配的邮件").Bold()
					gui.Text(c, "本地全文搜索：主题/发件人/正文，离线可用。").
						FontSize(12).TextColor(t.TextMuted)
				} else {
					gui.Text(c, "这个文件夹是空的").Bold()
					gui.Text(c, "点右上「同步」拉取最新邮件。").FontSize(12).TextColor(t.TextMuted)
				}
			})
			return
		}
		if unsynced := s.selectedUnsyncedOlder(); unsynced > 0 && s.searchApplied == "" {
			gui.Text(c, fmt.Sprintf("还有 %d 封更早邮件未同步，后台回补中", unsynced)).
				FontSize(11).TextColor(t.TextMuted).Padding(0, 16, 6, 16)
		}
		gui.Scroll(c).Grow(1).FillWidth().Children(func() {
			gui.Column(c).FillWidth().Children(func() {
				for _, m := range messages {
					s.messageRow(c, m)
				}
				if len(messages) >= s.pageLimit() {
					gui.Row(c).FillWidth().Padding(10, 16).Children(func() {
						if components.Button(c, "加载更多", components.ButtonSecondary).Clicked() {
							s.listLimit = s.pageLimit() + pageSize
							s.refresh()
						}
					})
				}
			})
		})
	})
}

// selectedFolderTotal is the server-reported total for the current
// view (0 when unknown), so the list can say 已加载 X / 共 Y.
func (s *uiState) selectedFolderTotal() int {
	for _, f := range s.folders {
		if s.viewAccountID == 0 && f.Folder.Special == s.selectedSpec {
			return f.Total
		}
		if s.viewAccountID != 0 && f.ID == s.selectedFold {
			return f.Total
		}
	}
	return 0
}

func (s *uiState) selectedUnsyncedOlder() int {
	for _, f := range s.folders {
		if s.viewAccountID == 0 && f.Folder.Special == s.selectedSpec {
			return f.UnsyncedOlder
		}
		if s.viewAccountID != 0 && f.ID == s.selectedFold {
			return f.UnsyncedOlder
		}
	}
	return 0
}

// searchFilters is the filter row under the list title while searching:
// attachment presence and date window; scope follows the current view.
func (s *uiState) searchFilters(c *gui.Context) {
	gui.Row(c).FillWidth().Padding(0, 16, 8, 16).Gap(6).AlignItems(gui.Center).Children(func() {
		attachLabel := "全部"
		if s.filterAttach {
			attachLabel = "有附件 ✓"
		}
		if components.Button(c, attachLabel, components.ButtonSecondary).Clicked() {
			s.filterAttach = !s.filterAttach
			s.refresh()
		}
		daysLabel := map[int]string{0: "全部日期", 1: "近 1 天", 7: "近 7 天", 30: "近 30 天"}[s.filterDays]
		if components.Button(c, daysLabel, components.ButtonSecondary).Clicked() {
			switch s.filterDays {
			case 0:
				s.filterDays = 1
			case 1:
				s.filterDays = 7
			case 7:
				s.filterDays = 30
			default:
				s.filterDays = 0
			}
			s.refresh()
		}
		scope := "全部账号"
		if s.viewAccountID != 0 {
			scope = "当前账号"
		}
		gui.Text(c, scope).FontSize(11)
	})
}

func (s *uiState) messageRow(c *gui.Context, m mailbox.Message) {
	t := c.Theme()
	selected := m.ID == s.selectedMsg
	row := gui.Row(c).Key(fmt.Sprintf("msg-%d", m.ID)).FillWidth().Padding(10, 14).
		Gap(8).Focusable().Cursor(gui.CursorPointer)
	if selected {
		row.Background(t.Background.Mix(t.Accent, 0.12))
	} else if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		if s.multiSelect {
			box := "☐"
			if s.checked[m.ID] {
				box = "☑"
			}
			gui.Text(c, box).FontSize(15)
		}
		// Account color bar in the unified view; slot kept otherwise so
		// rows do not shift between views.
		bar := gui.Box(c).Width(3).FillHeight().Radius(2)
		if s.viewAccountID == 0 || s.searchApplied != "" {
			if v := s.accountView(m.AccountID); v != nil {
				bar.Background(hexColor(v.Color))
			}
		}
		gui.Column(c).Grow(1).Gap(2).Children(func() {
			gui.Row(c).FillWidth().Gap(6).AlignItems(gui.Center).Children(func() {
				if !m.Message.Seen {
					gui.Box(c).Size(8, 8).Radius(4).Background(t.Accent)
				}
				from := m.Message.FromName
				if from == "" {
					from = m.Message.FromAddr
				}
				name := gui.Text(c, from).Grow(1).SingleLine()
				if !m.Message.Seen {
					name.Bold()
				} else {
					name.TextColor(t.TextMuted)
				}
				gui.Text(c, fmtTime(m.Message.DateUnixMilli)).FontSize(11).
					TextColor(t.TextMuted).SingleLine()
			})
			subject := m.Message.Subject
			if subject == "" {
				subject = "（无主题）"
			}
			if m.Message.Flagged {
				subject = "★ " + subject
			}
			if m.Message.HasAttachments {
				subject += " 📎"
			}
			subj := gui.Text(c, subject).SingleLine()
			if m.Message.Seen {
				subj.TextColor(t.TextMuted)
			}
			snippet := m.Message.Snippet
			if s.viewAccountID == 0 || s.searchApplied != "" {
				if _, domain, ok := strings.Cut(m.AccountEmail, "@"); ok {
					snippet += "  [" + domain + "]"
				}
			}
			gui.Text(c, snippet).FontSize(12).TextColor(t.TextMuted).SingleLine()
		})
	})
	if row.Clicked() {
		if s.multiSelect {
			if s.checked == nil {
				s.checked = map[int64]bool{}
			}
			s.checked[m.ID] = !s.checked[m.ID]
		} else {
			s.selectMessage(m.ID)
			s.detailOpen = true
		}
	}
}

// accountManagement lists accounts with two-step delete.
func (s *uiState) accountManagement(c *gui.Context) {
	t := c.Theme()
	gui.Column(c).FillWidth().Padding(8, 16).Gap(10).Children(func() {
		gui.Text(c, "账号管理").Bold()
		for _, v := range s.accounts {
			v := v
			gui.Row(c).FillWidth().Gap(9).AlignItems(gui.Center).Children(func() {
				avatar(c, strings.ToUpper(v.Account.Settings.Email[:1]), v.Color, 28)
				gui.Column(c).Grow(1).Gap(0).Children(func() {
					gui.Text(c, v.Account.Settings.Email).SingleLine()
					gui.Text(c, "凭据 "+v.Account.SecretMask).FontSize(11).
						TextColor(t.TextMuted).SingleLine()
				})
				if v.Status.NeedsReauth {
					components.TextBox(c, &s.reauthSecret, components.TextBoxOptions{}).
						Width(180).Placeholder("client_secret（如需）")
					if components.Button(c, "重新授权", components.ButtonPrimary).Clicked() {
						s.reauthorize(v.Account.ID)
					}
				}
				enableLabel := "停用同步"
				if !v.Account.Enabled {
					enableLabel = "启用同步"
				}
				if components.Button(c, enableLabel, components.ButtonSecondary).Clicked() {
					s.toggleAccountEnabled(v)
				}
				if s.pendingDelete == v.Account.ID {
					if components.Button(c, "确认删除", components.ButtonPrimary).Clicked() {
						_ = s.app.Mailbox.DeleteAccount(context.Background(), v.Account.ID)
						s.pendingDelete = 0
						s.viewAccountID = 0
						s.refresh()
					}
					if components.Button(c, "取消", components.ButtonSecondary).Clicked() {
						s.pendingDelete = -1
					}
				} else if components.Button(c, "删除", components.ButtonOutline).Clicked() {
					s.pendingDelete = v.Account.ID
					s.note = "删除将一并清除本地缓存与凭据"
				}
			})
		}
		if components.Button(c, "返回邮件", components.ButtonSecondary).Clicked() {
			s.pendingDelete = 0
			s.refresh()
		}
	})
}

// toggleAccountEnabled flips an account's enabled flag through
// UpdateAccount (re-enabling re-tests the connection; disabling
// stops the worker immediately and always succeeds).
func (s *uiState) toggleAccountEnabled(v mailbox.AccountView) {
	enabled := !v.Account.Enabled
	input := mailbox.AccountInput{Settings: v.Account.Settings}
	s.runAsync(func() {
		_, err := s.app.Mailbox.UpdateAccount(context.Background(), v.Account.ID, input, enabled)
		apply := func() {
			if err != nil {
				s.note = "更新账号失败：" + err.Error()
			} else if enabled {
				s.note = "已启用同步"
			} else {
				s.note = "已停用同步"
			}
			s.refresh()
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

// detailPane is the right column.
func (s *uiState) detailPane(c *gui.Context, narrow bool) {
	t := c.Theme()
	gui.Column(c).Grow(1).FillHeight().Background(t.Surface).Children(func() {
		if s.detail == nil {
			gui.Column(c).Padding(24).Gap(6).Children(func() {
				gui.Text(c, "选择一封邮件查看").TextColor(t.TextMuted)
			})
			return
		}
		m := s.detail
		gui.Scroll(c).Grow(1).FillWidth().Children(func() {
			gui.Column(c).FillWidth().Padding(20, 24).Gap(12).Children(func() {
				if narrow {
					if components.Button(c, "← 返回列表", components.ButtonSecondary).Clicked() {
						s.detailOpen = false
					}
				}
				subject := m.Message.Subject
				if subject == "" {
					subject = "（无主题）"
				}
				gui.Text(c, subject).FontSize(19).Bold()
				gui.Row(c).FillWidth().Gap(10).AlignItems(gui.Center).Children(func() {
					color := "#8a6d3b"
					if v := s.accountView(m.AccountID); v != nil {
						color = v.Color
					}
					glyph := "?"
					if m.Message.FromName != "" {
						glyph = strings.ToUpper(m.Message.FromName[:1])
					} else if m.Message.FromAddr != "" {
						glyph = strings.ToUpper(m.Message.FromAddr[:1])
					}
					avatar(c, glyph, color, 32)
					gui.Column(c).Grow(1).Gap(0).Children(func() {
						from := m.Message.FromName
						if from == "" {
							from = m.Message.FromAddr
						}
						gui.Text(c, from).Bold().SingleLine()
						gui.Text(c, fmt.Sprintf("%s · %s · 收至 %s",
							m.Message.FromAddr,
							time.UnixMilli(m.Message.DateUnixMilli).Format("2006-01-02 15:04"),
							m.AccountEmail)).FontSize(12).TextColor(t.TextMuted).SingleLine()
					})
					if components.Button(c, "↩ 回复", components.ButtonSecondary).Clicked() {
						s.openReply(m, false)
					}
					if components.Button(c, "全部回复", components.ButtonSecondary).Clicked() {
						s.openReply(m, true)
					}
					if components.Button(c, "↪ 转发", components.ButtonSecondary).Clicked() {
						s.openForward(m)
					}
				})
				s.detailOps(c, m)
				if m.Message.RemoteImages {
					gui.Row(c).FillWidth().Padding(9, 12).Radius(8).Gap(8).
						Background(t.Background.Mix(t.Accent, 0.14)).AlignItems(gui.Center).
						Children(func() {
							label := "🛡 已拦截远程图片（防追踪像素）"
							if m.Message.ImagesAllowed {
								label = "已放行远程图片（文本视图不加载图片）"
							}
							gui.Text(c, label).FontSize(12).Grow(1)
							btn := "显示图片"
							if m.Message.ImagesAllowed {
								btn = "重新拦截"
							}
							if components.Button(c, btn, components.ButtonSecondary).Clicked() {
								_ = s.app.Mailbox.SetImagesAllowed(context.Background(),
									m.ID, !m.Message.ImagesAllowed)
								s.refresh()
							}
						})
				}
				body := m.Message.BodyText
				switch {
				case s.bodyLoading && !m.Message.BodyFetched:
					body = "正文拉取中…"
				case !m.Message.BodyFetched:
					body = "（正文尚未拉取，联网后自动补齐；已同步邮件断网可读）"
				case strings.TrimSpace(body) == "":
					body = "（无正文）"
				}
				gui.Text(c, body)
				if len(m.Message.Links) > 0 {
					gui.Column(c).FillWidth().Gap(4).Children(func() {
						gui.Text(c, "链接（真实域名）").FontSize(12).Bold()
						for _, link := range m.Message.Links {
							label := link.Domain
							if link.Text != "" && link.Text != link.URL {
								label = link.Text + " → " + link.Domain
							}
							gui.Text(c, "🔗 "+label).FontSize(12).
								TextColor(t.TextMuted).SingleLine()
						}
					})
				}
				if len(m.Attachments) > 0 {
					gui.Column(c).FillWidth().Gap(8).Children(func() {
						gui.Text(c, "附件").FontSize(12).Bold()
						for _, att := range m.Attachments {
							s.attachmentCard(c, att)
						}
					})
				}
			})
		})
	})
}

// attachmentCard is one attachment: metadata, download/save actions and
// image preview once downloaded.
func (s *uiState) attachmentCard(c *gui.Context, att mailbox.Attachment) {
	t := c.Theme()
	gui.Column(c).Key(fmt.Sprintf("att-%d", att.ID)).FillWidth().Padding(9, 12).
		Radius(10).Gap(6).Background(t.Background).Border(1, t.Border).Children(func() {
		gui.Row(c).FillWidth().Gap(8).AlignItems(gui.Center).Children(func() {
			gui.Column(c).Grow(1).Gap(0).Children(func() {
				name := att.Meta.Filename
				if name == "" {
					name = "（未命名附件）"
				}
				gui.Text(c, "📄 "+name).FontSize(12).Bold().SingleLine()
				gui.Text(c, fmt.Sprintf("%s · %s", fmtSize(att.Meta.Size), att.Meta.MimeType)).
					FontSize(11).TextColor(t.TextMuted).SingleLine()
			})
			if !att.Downloaded() {
				if components.Button(c, "下载", components.ButtonSecondary).Clicked() {
					s.downloadAttachment(att.ID)
				}
			} else {
				if components.Button(c, "保存副本", components.ButtonSecondary).Clicked() {
					s.saveAttachment(att)
				}
			}
		})
		if att.Downloaded() && strings.HasPrefix(att.Meta.MimeType, "image/") {
			if bitmap := s.previewBitmap(att); bitmap != nil {
				gui.Image(c, bitmap).Width(320)
			}
		}
	})
}

func (s *uiState) downloadAttachment(id int64) {
	s.note = "附件下载中…"
	s.runAsync(func() {
		_, err := s.app.Mailbox.DownloadAttachment(context.Background(), id)
		apply := func() {
			if err != nil {
				s.note = "附件下载失败：" + err.Error()
			} else {
				s.note = "附件已下载到本地（内容寻址去重）"
			}
			s.refresh()
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

func (s *uiState) saveAttachment(att mailbox.Attachment) {
	home, err := os.UserHomeDir()
	if err != nil {
		s.note = "保存失败：" + err.Error()
		return
	}
	path, err := s.app.Mailbox.SaveAttachmentCopy(att, filepath.Join(home, "Downloads"))
	if err != nil {
		s.note = "保存失败：" + err.Error()
		return
	}
	s.note = "已保存到 " + path
}

// previewBitmap decodes a downloaded image attachment once and caches it.
func (s *uiState) previewBitmap(att mailbox.Attachment) *gui.Bitmap {
	if s.preview == nil {
		s.preview = map[int64]*gui.Bitmap{}
	}
	if bitmap, ok := s.preview[att.ID]; ok {
		return bitmap
	}
	data, err := s.app.Mailbox.AttachmentBytes(att)
	if err != nil {
		return nil
	}
	bitmap, err := gui.DecodeBitmapScaled(data, 640)
	if err != nil {
		return nil
	}
	s.preview[att.ID] = bitmap
	return bitmap
}

func fmtSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// ---- add-account form (from P0, security fields carried explicitly) ----

func (s *uiState) preset() (name string, hint string) {
	for _, p := range s.app.Mailbox.Presets() {
		if p.Name == s.presetName {
			return p.Kind, p.SecretHint
		}
	}
	return "manual", ""
}

func (s *uiState) applyPreset(name string) {
	for _, p := range s.app.Mailbox.Presets() {
		if p.Name == name {
			s.appliedPreset = name
			s.imapHost, s.imapPort, s.imapSecurity = p.IMAPHost, strconv.Itoa(p.IMAPPort), p.IMAPSecurity
			s.smtpHost, s.smtpPort, s.smtpSecurity = p.SMTPHost, strconv.Itoa(p.SMTPPort), p.SMTPSecurity
			s.authKind = p.AuthKind
			return
		}
	}
}

// input builds the form value; port parse errors surface instead of
// silently becoming 0 (which used to fall back to preset ports and
// test the wrong server).
func (s *uiState) input() (mailbox.AccountInput, error) {
	kind, _ := s.preset()
	imapPort, err := parsePort("IMAP", s.imapPort)
	if err != nil {
		return mailbox.AccountInput{}, err
	}
	smtpPort, err := parsePort("SMTP", s.smtpPort)
	if err != nil {
		return mailbox.AccountInput{}, err
	}
	settings := mail.Settings{
		Email: strings.TrimSpace(s.email), DisplayName: strings.TrimSpace(s.displayName),
		ProviderKind: kind,
		IMAPHost:     strings.TrimSpace(s.imapHost), IMAPPort: imapPort, IMAPSecurity: s.imapSecurity,
		SMTPHost: strings.TrimSpace(s.smtpHost), SMTPPort: smtpPort, SMTPSecurity: s.smtpSecurity,
		AuthKind: s.authKind,
	}
	return mailbox.AccountInput{Settings: settings, Secret: s.secret}, nil
}

func parsePort(label, text string) (int, error) {
	port, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("%s 端口不正确：%q（须为 1–65535 的数字）", label, text)
	}
	return port, nil
}

func (s *uiState) testConnection() {
	if s.busy {
		return
	}
	input, err := s.input()
	if err != nil {
		s.formErr = err.Error()
		return
	}
	s.busy, s.formErr, s.formOK, s.formFolders = true, "", "", nil
	s.runAsync(func() {
		result, err := s.app.Mailbox.TestConnection(context.Background(), input)
		apply := func() {
			s.busy = false
			if err != nil {
				s.formErr = err.Error()
				return
			}
			s.formFolders = result.Folders
			s.formOK = fmt.Sprintf("连接成功，共 %d 个文件夹", len(result.Folders))
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

func (s *uiState) saveAccount() {
	if s.busy {
		return
	}
	input, err := s.input()
	if err != nil {
		s.formErr = err.Error()
		return
	}
	s.busy, s.formErr, s.formOK = true, "", ""
	s.runAsync(func() {
		account, result, err := s.app.Mailbox.AddAccount(context.Background(), input)
		apply := func() {
			s.busy = false
			if err != nil {
				s.formErr = err.Error()
				return
			}
			s.formFolders = result.Folders
			s.formOK = "账号已保存"
			s.secret = ""
			s.showForm = false
			s.viewAccountID = account.ID
			s.refresh()
			s.syncNow()
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

func (s *uiState) accountForm(c *gui.Context) {
	t := c.Theme()
	_, hint := s.preset()
	gui.Column(c).FillWidth().Padding(14).Radius(8).Gap(10).
		Background(t.Surface).Children(func() {
		gui.Row(c).FillWidth().AlignItems(gui.Center).Children(func() {
			gui.Text(c, "添加账号").FontSize(15).Bold().Grow(1)
			if components.Button(c, "收起", components.ButtonSecondary).Clicked() {
				s.showForm = false
				s.showSecret = false
			}
		})

		names := make([]string, 0)
		for _, p := range s.app.Mailbox.Presets() {
			names = append(names, p.Name)
		}
		field(c, "服务商", func() {
			sel := components.Select(c, &s.presetName)
			sel.Trigger.Label("服务商")
			sel.Trigger.Children(func() { components.Text(c, s.presetName).SingleLine() })
			sel.Popup(func(panel gui.Element) {
				for _, name := range names {
					item := sel.Item(name)
					item.Children(func() { components.Text(c, name).SingleLine() })
				}
			})
		})
		field(c, "邮箱地址", func() {
			components.TextBox(c, &s.email, components.TextBoxOptions{}).
				FillWidth().Placeholder("you@example.com")
		})
		field(c, "显示名称（可选）", func() {
			components.TextBox(c, &s.displayName, components.TextBoxOptions{}).FillWidth()
		})
		field(c, "密码 / 授权码", func() {
			gui.Row(c).FillWidth().Gap(8).AlignItems(gui.Center).Children(func() {
				gui.Column(c).Grow(1).Children(func() {
					box := components.TextBox(c, &s.secret, components.TextBoxOptions{}).
						FillWidth().Placeholder(hint)
					if !s.showSecret {
						box.Password()
					}
				})
				label := "显示"
				if s.showSecret {
					label = "隐藏"
				}
				if components.Button(c, label, components.ButtonSecondary).Clicked() {
					s.showSecret = !s.showSecret
				}
			})
		})
		gui.Row(c).FillWidth().Gap(10).Children(func() {
			gui.Column(c).Grow(1).Children(func() {
				field(c, "IMAP 服务器", func() {
					components.TextBox(c, &s.imapHost, components.TextBoxOptions{}).FillWidth()
				})
			})
			gui.Column(c).Width(90).Children(func() {
				field(c, "端口", func() {
					components.TextBox(c, &s.imapPort, components.TextBoxOptions{}).FillWidth()
				})
			})
		})
		gui.Row(c).FillWidth().Gap(10).Children(func() {
			gui.Column(c).Grow(1).Children(func() {
				field(c, "SMTP 服务器", func() {
					components.TextBox(c, &s.smtpHost, components.TextBoxOptions{}).FillWidth()
				})
			})
			gui.Column(c).Width(90).Children(func() {
				field(c, "端口", func() {
					components.TextBox(c, &s.smtpPort, components.TextBoxOptions{}).FillWidth()
				})
			})
		})

		// Security mode per protocol: presets fill these, manual /
		// enterprise servers often need STARTTLS on 587/143.
		gui.Row(c).FillWidth().Gap(10).Children(func() {
			gui.Column(c).Grow(1).Children(func() {
				field(c, "IMAP 安全模式", func() {
					securityPicker(c, &s.imapSecurity)
				})
			})
			gui.Column(c).Grow(1).Children(func() {
				field(c, "SMTP 安全模式", func() {
					securityPicker(c, &s.smtpSecurity)
				})
			})
		})

		if kind, _ := s.preset(); s.app.Mailbox.OAuthSupported(kind) {
			field(c, "OAuth client_id（自备，注册方法见 README）", func() {
				components.TextBox(c, &s.oauthClientID, components.TextBoxOptions{}).
					FillWidth().Placeholder("xxxx.apps.googleusercontent.com / 应用 ID")
			})
			if s.app.Mailbox.OAuthClientSecretRequired(kind) {
				field(c, "OAuth client_secret（桌面应用的 secret 非机密，仍加密存本机）", func() {
					components.TextBox(c, &s.oauthClientSecret, components.TextBoxOptions{}).
						FillWidth().Placeholder("注册桌面应用时与 client_id 一起生成")
				})
			} else {
				gui.Text(c, "该服务商为公共客户端 OAuth，无需 client_secret。").
					FontSize(12).TextColor(t.TextMuted)
			}
			oauthLabel := "OAuth 登录并保存"
			if s.busy {
				oauthLabel = "等待浏览器授权…"
			}
			if components.Button(c, oauthLabel, components.ButtonPrimary).Clicked() {
				s.saveOAuthAccount()
			}
			gui.Text(c, "点后打开系统浏览器授权，完成后自动测试并保存；refresh token 加密存本机。").
				FontSize(12).TextColor(t.TextMuted)
		}
		if s.formErr != "" {
			gui.Text(c, s.formErr).TextColor(t.Danger)
		}
		if s.formOK != "" {
			gui.Text(c, s.formOK).TextColor(t.Success)
		}
		if len(s.formFolders) > 0 {
			gui.Column(c).Gap(2).Children(func() {
				gui.Text(c, "文件夹").Bold().FontSize(13)
				for _, folder := range s.formFolders {
					label := folder.Name
					if folder.Special != "" {
						label += "（" + string(folder.Special) + "）"
					}
					gui.Text(c, label).FontSize(12).TextColor(t.TextMuted).SingleLine()
				}
			})
		}

		gui.Row(c).Gap(10).Children(func() {
			testLabel := "连接测试"
			saveLabel := "测试并保存"
			if s.busy {
				testLabel, saveLabel = "测试中…", "保存中…"
			}
			if components.Button(c, testLabel, components.ButtonSecondary).Clicked() {
				s.testConnection()
			}
			if components.Button(c, saveLabel, components.ButtonPrimary).Clicked() {
				s.saveAccount()
			}
		})
		gui.Text(c, "凭据加密保存在本机，界面只显示掩码。备份请拷贝整个数据目录（含 .secret.key）。").
			FontSize(12).TextColor(t.TextMuted)
	})
}

// securityPicker is a TLS / STARTTLS toggle pair. Plaintext is not
// an option.
func securityPicker(c *gui.Context, value *mail.Security) {
	gui.Row(c).Gap(6).Children(func() {
		for _, option := range []struct {
			label string
			mode  mail.Security
		}{{"TLS（隐式）", mail.SecurityTLS}, {"STARTTLS", mail.SecurityStartTLS}} {
			option := option
			label := option.label
			style := components.ButtonSecondary
			if *value == option.mode {
				label = "✓ " + label
				style = components.ButtonPrimary
			}
			if components.Button(c, label, style).Clicked() {
				*value = option.mode
			}
		}
	})
}

func field(c *gui.Context, label string, build func()) {
	gui.Column(c).Gap(4).Children(func() {
		gui.Text(c, label).FontSize(13).Bold()
		build()
	})
}

// toggleNotifications flips the new-mail notification switch and
// persists it to the config file.
func (s *uiState) toggleNotifications() {
	enabled := !s.app.Mailbox.NotifyPrefs.Enabled
	s.app.Mailbox.NotifyPrefs.Enabled = enabled
	_ = s.app.Cfg.Update(func(snap *config.Snapshot) {
		snap.Notifications = &enabled
	})
	if enabled {
		s.note = "新邮件通知已开启"
	} else {
		s.note = "新邮件通知已关闭（未读角标仍更新）"
	}
}

// toggleQuietHours flips the quiet-hours switch (default on,
// 22 → 8; the window itself is editable in the config file) and
// persists it.
func (s *uiState) toggleQuietHours() {
	enabled := !s.app.Mailbox.NotifyPrefs.QuietHours
	s.app.Mailbox.NotifyPrefs.QuietHours = enabled
	_ = s.app.Cfg.Update(func(snap *config.Snapshot) {
		snap.QuietHours = &enabled
	})
	prefs := s.app.Mailbox.NotifyPrefs
	if enabled {
		s.note = fmt.Sprintf("勿扰已开启（%d:00–%d:00 只更新角标，不弹窗）",
			prefs.QuietStart, prefs.QuietEnd)
	} else {
		s.note = "勿扰已关闭（夜间新邮件也会弹窗）"
	}
}

// saveOAuthAccount runs the browser authorization flow for the form's
// preset, then tests and saves like the password path.
func (s *uiState) saveOAuthAccount() {
	if s.busy {
		return
	}
	input, err := s.input()
	if err != nil {
		s.formErr = err.Error()
		return
	}
	s.busy, s.formErr, s.formOK = true, "", ""
	clientID := strings.TrimSpace(s.oauthClientID)
	clientSecret := strings.TrimSpace(s.oauthClientSecret)
	s.runAsync(func() {
		account, result, err := s.app.Mailbox.AddOAuthAccount(
			context.Background(), input, clientID, clientSecret)
		apply := func() {
			s.busy = false
			if err != nil {
				s.formErr = err.Error()
				return
			}
			s.formFolders = result.Folders
			s.oauthClientSecret = ""
			s.formOK = "OAuth 账号已保存"
			s.showForm = false
			s.viewAccountID = account.ID
			s.refresh()
			s.syncNow()
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

// reauthorize re-runs OAuth for an account whose refresh token died,
// reusing its stored client_id.
func (s *uiState) reauthorize(accountID int64) {
	s.runAsync(func() {
		err := s.app.Mailbox.ReauthorizeOAuth(context.Background(), accountID, "", strings.TrimSpace(s.reauthSecret))
		apply := func() {
			if err != nil {
				s.note = "重新授权失败：" + err.Error()
				return
			}
			s.note = "重新授权成功"
			s.refresh()
			s.syncNow()
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}
