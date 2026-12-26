// Package ui is the desktop shell: three-pane mail reading (account
// account modal + folders, message list, detail) per docs/06-ui-design.md.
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
	// Account management modal (P10): left account list, right detail.
	accountModal   bool
	manageSelected int64 // 0 = unified view row
	editingID      int64 // account being edited in the form, 0 = adding
	// Draggable list pane width (P10), persisted to config.
	listWidth      float32
	listWidthSaved float32
	// RailCollapsed is the manual icon-only left rail (P15),
	// persisted to config; narrow windows collapse regardless.
	railCollapsed bool
	// Move-to dropdown choices (folder names), detail + bulk.
	moveChoice     string
	bulkMoveChoice string
	showMovePicker bool
	showBulkMove   bool
	// WebView body rendering (P11); nil in tests / when the system
	// webview is unavailable, then the plain-text view shows.
	mailView       *mygo.WebView
	mailRulesBlock *mygo.ContentRules
	mailRulesAllow *mygo.ContentRules
	mailViewKey    string
	plainText      bool
	// Tray (P11): created in run.go; quitting bypasses close-to-tray.
	tray           *mygo.Tray
	trayUnreadItem *mygo.MenuItem
	quitting       bool
	closeToTray    bool
	folders        []mailbox.Folder
	selectedSpec   mail.SpecialUse
	selectedFold   int64
	messages       []mailbox.Message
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
	showPending    bool
	pendingOps     []mailbox.PendingOp
	multiSelect    bool
	checked        map[int64]bool
	moveTargets    []mailbox.Folder
	moveTargetsFor int64
	// Delete confirmation modal (P19): every delete path (detail,
	// bulk, context menu) lands here; deleteTrash counts how many
	// of deleteIDs already sit in trash (permanent expunge).
	deleteModal bool
	deleteIDs   []int64
	deleteTrash int
	// Context-menu move submenu folder cache, per account.
	ctxMoveFolders []mailbox.Folder
	ctxMoveFor     int64

	// Compose modal + drafts/outbox (P3, modal since P12).
	// composeOpen is the editor session; composeModal is the gui.Modal
	// visibility flag (backdrop/Esc flips it, which the view turns
	// into a close request so unsaved edits get a confirmation).
	composeOpen    bool
	composeModal   bool
	cConfirmClose  bool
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
	// Network proxy (P17): global modal + per-account form override.
	proxyModal        bool
	globalProxy       proxyForm
	proxyTestHost     string
	proxyTestPort     string
	proxyTestSecurity mail.Security
	proxyBusy         bool
	proxyErr          string
	proxyOK           string
	proxyMode         mail.ProxyMode
	accountProxy      proxyForm
	notifyBanner      string
	formErr           string
	formOK            string
	formFolders       []mail.Folder
}

func newUIState(a *app.App) *uiState {
	s := &uiState{app: a, presetName: "Gmail", imapPort: "993", smtpPort: "465",
		selectedSpec: mail.SpecialInbox, listLimit: pageSize, listWidth: defaultListWidth,
		proxyMode: mail.ProxyInherit, proxyTestSecurity: mail.SecurityTLS}
	if w := a.Cfg.Get().ListWidth; w > 0 {
		s.listWidth = clampListWidth(float32(w))
	}
	s.listWidthSaved = s.listWidth
	s.closeToTray = a.Cfg.Get().CloseToTrayEnabled()
	s.railCollapsed = a.Cfg.Get().RailCollapsed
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

// List pane width bounds for the draggable divider (P10).
const (
	defaultListWidth = 330
	minListWidth     = 240
	maxListWidth     = 560
)

func clampListWidth(w float32) float32 {
	if w < minListWidth {
		return minListWidth
	}
	if w > maxListWidth {
		return maxListWidth
	}
	return w
}

// persistListWidth saves the divider position once it settles
// (called per frame; writes only on change).
func (s *uiState) persistListWidth() {
	s.listWidth = clampListWidth(s.listWidth)
	if s.listWidth == s.listWidthSaved {
		return
	}
	s.listWidthSaved = s.listWidth
	w := int(s.listWidth + 0.5)
	_ = s.app.Cfg.Update(func(snap *config.Snapshot) { snap.ListWidth = w })
}

// toggleRail flips the manual icon-only rail and persists it.
func (s *uiState) toggleRail() {
	s.railCollapsed = !s.railCollapsed
	v := s.railCollapsed
	_ = s.app.Cfg.Update(func(snap *config.Snapshot) { snap.RailCollapsed = v })
}

// railDot is the unread/conflict dot shown on collapsed rail icons.
func railDot(c *gui.Context, danger bool) {
	t := c.Theme()
	color := t.Accent
	if danger {
		color = t.Danger
	}
	gui.Box(c).Size(7, 7).Radius(4).Background(color)
}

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

func folderIcon(f mailbox.Folder) *gui.SVG {
	switch f.Folder.Special {
	case mail.SpecialInbox:
		return iconInbox
	case mail.SpecialSent:
		return iconSend
	case mail.SpecialDrafts:
		return iconDraft
	case mail.SpecialTrash:
		return iconTrash
	case mail.SpecialJunk:
		return iconJunk
	case mail.SpecialArchive:
		return iconArchive
	}
	return iconFolder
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
	width, height := c.Size()
	narrow := width > 0 && width < 900

	gui.Column(c).FillWidth().FillHeight().Background(t.Background).Children(func() {
		s.header(c, narrow)
		hairline(c)
		if s.notifyBanner != "" {
			gui.Row(c).FillWidth().Padding(6, 16).Gap(8).AlignItems(gui.Center).
				Background(t.Background.Mix(t.Accent, 0.07)).Children(func() {
				icon(c, iconBell, 16, t.TextMuted)
				gui.Text(c, s.notifyBanner).FontSize(fontMeta).Grow(1).SingleLine()
				if components.Button(c, "知道了", components.ButtonGhost).Clicked() {
					s.notifyBanner = ""
				}
			})
		}
		s.proxyModalView(c, width)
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
				if components.Button(c, "重试", components.ButtonGhost).Clicked() {
					s.refresh()
				}
			})
			return
		}
		if len(s.accounts) == 0 {
			gui.Column(c).Grow(1).FillWidth().Padding(40).Gap(12).Children(func() {
				gui.Text(c, "还没有账号").FontSize(fontTitle).Bold()
				gui.Text(c, "点「添加账号」，选服务商预设，填邮箱与授权码，连接测试通过后保存。邮件只同步到本机。").
					TextColor(t.TextMuted)
				if components.Button(c, "添加账号", components.ButtonGhost).Clicked() {
					s.showForm = true
				}
			})
			return
		}
		gui.Row(c).Grow(1).FillWidth().Children(func() {
			s.rail(c, narrow || s.railCollapsed)
			vHairline(c)
			if narrow && s.detailOpen && s.detail != nil {
				s.detailPane(c, true)
			} else if narrow {
				s.listPane(c, narrow)
			} else {
				// Draggable divider between list and detail (P10):
				// drag or arrow keys resize, double-click resets.
				split := gui.Split(c, &s.listWidth,
					func() { s.listPane(c, false) },
					func() { s.detailPane(c, false) })
				split.Grow(1).FillHeight().SplitReset(defaultListWidth)
				if split.Changed() {
					s.persistListWidth()
				}
			}
		})
		s.accountModalView(c, width)
		s.composeModalView(c, width, height)
		s.deleteModalView(c, width)
		if s.note != "" {
			gui.Text(c, s.note).FontSize(fontMeta).TextColor(t.TextMuted).Padding(6, 16)
		}
	})
}

// header is the self-drawn title bar (frameless window, P11):
// logo/title, search, sync, compose, overflow menu and window
// controls on one draggable row; double-click toggles maximize.
// All header buttons are icon-only (P22), names in tooltips.
func (s *uiState) header(c *gui.Context, narrow bool) {
	t := c.Theme()
	row := gui.Row(c).FillWidth().AlignItems(gui.Center).Gap(8).Padding(6, 8, 6, 16).
		Background(t.Surface).DragWindow()
	if row.WindowDoubleClicked() && s.win != nil {
		s.win.ToggleMaximize()
	}
	row.Children(func() {
		gui.Image(c, logoBitmap).Size(28, 28).Radius(6).Label("MailPrune")
		gui.Column(c).Gap(0).Children(func() {
			gui.Text(c, "MailPrune").FontSize(fontBody).Bold()
			if !narrow {
				gui.Text(c, "本地邮箱 · 数据不出本机").FontSize(fontMeta).TextColor(t.TextMuted)
			}
		})
		gui.Spacer(c)
		placeholder := "搜索全部账号"
		if s.viewAccountID != 0 {
			if v := s.accountView(s.viewAccountID); v != nil {
				placeholder = "搜索 " + v.Account.Settings.Email
			}
		}
		searchWidth := float32(220)
		if narrow {
			searchWidth = 150
		}
		components.TextBox(c, &s.search, components.TextBoxOptions{LeadingIcon: iconSearch}).
			Width(searchWidth).Placeholder(placeholder).
			Background(t.Background).Border(0, gui.Color{})
		if headerIconButton(c, iconSearch, "搜索", components.ButtonGhost).Clicked() {
			s.listLimit = pageSize
			s.searchApplied = strings.TrimSpace(s.search)
			s.selectedMsg = 0
			s.detail = nil
			s.refresh()
		}
		if s.searchApplied != "" {
			if headerIconButton(c, iconX, "清除搜索", components.ButtonGhost).Clicked() {
				s.listLimit = pageSize
				s.search, s.searchApplied = "", ""
				s.refresh()
			}
		}
		syncLabel := "同步"
		if s.syncing {
			syncLabel = "同步中…"
		}
		if headerIconButton(c, iconSync, syncLabel, components.ButtonGhost).Clicked() {
			s.syncNow()
		}
		if headerIconButton(c, iconPen, "写邮件", components.ButtonPrimary).Clicked() {
			if len(s.accounts) == 0 {
				s.note = "先添加账号再写邮件"
			} else {
				s.openCompose(mailbox.DraftInput{AccountID: s.defaultComposeAccount()})
			}
		}
		s.headerOverflow(c)
		s.windowControls(c)
	})
}

// rail is the left column: account card, folders, sync status.
func (s *uiState) rail(c *gui.Context, narrow bool) {
	t := c.Theme()
	railWidth := float32(210)
	if narrow {
		railWidth = 64
	}
	gui.Column(c).Width(railWidth).FillHeight().Padding(8).Gap(2).
		Background(t.Background).Children(func() {
		s.accountCard(c, narrow)
		for _, f := range s.folders {
			s.folderRow(c, f, narrow)
		}
		s.outboxRow(c, narrow)
		s.pendingRow(c, narrow)
		gui.Spacer(c)
		s.railToggle(c, narrow)
		if !narrow {
			gui.Column(c).Gap(2).Padding(8, 8, 0, 8).Children(func() {
				gui.Row(c).Gap(6).AlignItems(gui.Center).Children(func() {
					gui.Box(c).Size(7, 7).Radius(4).Background(s.syncDotColor(c))
					gui.Text(c, s.syncStatusLine()).FontSize(fontMeta).TextColor(t.TextMuted).Grow(1)
				})
				gui.Text(c, "凭据加密存于本机").FontSize(fontMeta).TextColor(t.TextMuted)
			})
		}
	})
}

// railToggle is the collapse/expand button at the rail bottom.
func (s *uiState) railToggle(c *gui.Context, narrow bool) {
	t := c.Theme()
	label, svg := "收缩左栏", iconRailClose
	if s.railCollapsed {
		label, svg = "展开左栏", iconRailOpen
	}
	row := centerRailRow(gui.Row(c).Key("rail-toggle").FillWidth().Padding(6, 8).Radius(6).
		Gap(8).AlignItems(gui.Center).Focusable().Cursor(gui.CursorPointer).
		Label(label), narrow, 6)
	if narrow {
		row.Tooltip(label)
	}
	if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		icon(c, svg, 16, t.TextMuted)
		if !narrow {
			gui.Text(c, label).FontSize(fontMeta).TextColor(t.TextMuted).Grow(1).SingleLine()
		}
	})
	if row.Clicked() {
		s.toggleRail()
	}
}

func (s *uiState) syncStatusLine() string {
	if s.viewAccountID == 0 {
		return fmt.Sprintf("%d 个账号后台同步", len(s.accounts))
	}
	v := s.accountView(s.viewAccountID)
	if v == nil {
		return ""
	}
	switch v.Status.State {
	case mailbox.SyncOK:
		if v.Status.UnsyncedOlder > 0 {
			return fmt.Sprintf("已同步 · 还有 %d 封更早邮件回补中", v.Status.UnsyncedOlder)
		}
		if v.Status.Partial {
			return "部分同步，继续拉取中…"
		}
		return "已同步 · " + fmtTime(v.Status.LastSyncAt)
	case mailbox.SyncRunning:
		return "同步中…"
	case mailbox.SyncFailed:
		return "同步失败：" + v.Status.Err
	default:
		return "未同步，点右上同步"
	}
}

func (s *uiState) syncDotColor(c *gui.Context) gui.Color {
	t := c.Theme()
	if s.viewAccountID == 0 {
		return hexColor("#5a9e6f")
	}
	if v := s.accountView(s.viewAccountID); v != nil {
		switch v.Status.State {
		case mailbox.SyncOK:
			return hexColor("#5a9e6f")
		case mailbox.SyncFailed:
			return t.Danger
		case mailbox.SyncRunning:
			return t.Accent
		}
	}
	return t.TextMuted
}

func avatar(c *gui.Context, label, color string, size float32) {
	gui.Box(c).Size(size, size).Radius(size / 2).Center().Background(hexColor(color)).
		Children(func() {
			gui.Text(c, label).Bold().TextColor(gui.RGBA(255, 255, 255, 1))
		})
}

// accountCard is the rail entry; clicking opens the account
// management modal (quick switching lives in its left column).
func (s *uiState) accountCard(c *gui.Context, narrow bool) {
	t := c.Theme()
	row := centerRailRow(gui.Row(c).Key("account-card").FillWidth().Padding(8).Radius(8).Gap(8).
		AlignItems(gui.Center).Focusable().Cursor(gui.CursorPointer).Label("账号管理"), narrow, 8)
	if narrow {
		row.Tooltip("账号管理")
	}
	if row.Hovered() || s.accountModal {
		row.Background(t.Surface)
	}
	row.Children(func() {
		if s.viewAccountID == 0 {
			gui.Box(c).Size(28, 28).Radius(14).Center().Background(hexColor("#8a6d3b")).
				Children(func() { icon(c, iconLayers, 16, gui.RGBA(255, 255, 255, 1)) })
			if !narrow {
				gui.Column(c).Grow(1).Gap(0).Children(func() {
					gui.Text(c, "统一收件箱").Bold().SingleLine()
					gui.Text(c, fmt.Sprintf("%d 个账号 · 未读 %d", len(s.accounts), s.totalUnread())).
						FontSize(fontMeta).TextColor(t.TextMuted).SingleLine()
				})
				icon(c, iconChevron, 16, t.TextMuted)
			}
		} else if v := s.accountView(s.viewAccountID); v != nil {
			name := v.Account.Settings.DisplayName
			if name == "" {
				name = v.Account.Settings.Email
			}
			avatar(c, strings.ToUpper(name[:1]), v.Color, 28)
			if !narrow {
				gui.Column(c).Grow(1).Gap(0).Children(func() {
					gui.Text(c, name).Bold().SingleLine()
					gui.Text(c, v.Account.Settings.Email).FontSize(fontMeta).
						TextColor(t.TextMuted).SingleLine()
				})
				icon(c, iconChevron, 16, t.TextMuted)
			}
		}
	})
	if row.Clicked() {
		s.manageSelected = s.viewAccountID
		s.pendingDelete = 0
		s.accountModal = true
	}
}

func accountStatusText(v mailbox.AccountView) string {
	if !v.Account.Enabled {
		return "已停用同步"
	}
	switch v.Status.State {
	case mailbox.SyncOK:
		return "已同步 · " + fmtTime(v.Status.LastSyncAt)
	case mailbox.SyncRunning:
		return "同步中…"
	case mailbox.SyncFailed:
		if v.Status.NeedsReauth {
			return "OAuth 授权失效，需重新授权"
		}
		return "同步失败"
	}
	return "未同步"
}

// accountModalView is the account management dialog: left column
// lists unified + accounts (quick switching), right column shows
// the selected account's detail and actions. Narrow windows stack.
func (s *uiState) accountModalView(c *gui.Context, width float32) {
	if !s.accountModal {
		return
	}
	t := c.Theme()
	gui.Modal(c, &s.accountModal, func() {
		panelW := float32(780)
		if width > 0 && width-48 < panelW {
			panelW = width - 48
		}
		stacked := panelW < 560
		gui.Column(c).Width(panelW).MaxHeight(660).Padding(16).Radius(12).Gap(12).
			Background(t.Surface).Border(1, t.Border).Children(func() {
			gui.Row(c).FillWidth().AlignItems(gui.Center).Gap(8).Children(func() {
				icon(c, iconGear, 16, t.TextMuted)
				gui.Text(c, "账号管理").FontSize(fontTitle).Bold().Grow(1)
				if iconButton(c, iconX, "关闭", components.ButtonGhost).Clicked() {
					s.accountModal = false
				}
			})
			body := gui.Row(c).FillWidth().Gap(16)
			if stacked {
				body = gui.Column(c).FillWidth().Gap(16)
			}
			body.Children(func() {
				s.accountModalList(c, stacked)
				if !stacked {
					vHairline(c)
				}
				s.accountModalDetail(c, stacked)
			})
		})
	})
}

func (s *uiState) accountModalList(c *gui.Context, stacked bool) {
	t := c.Theme()
	col := gui.Column(c).Gap(2)
	if stacked {
		col.FillWidth()
	} else {
		col.Width(264)
	}
	col.Children(func() {
		s.manageRow(c, 0, "", "#8a6d3b", "统一收件箱", "全部账号聚合", s.totalUnread())
		for _, v := range s.accounts {
			name := v.Account.Settings.DisplayName
			if name == "" {
				name = v.Account.Settings.Email
			}
			s.manageRow(c, v.Account.ID, strings.ToUpper(name[:1]), v.Color,
				v.Account.Settings.Email, accountStatusText(v), v.Unread)
		}
		gui.Row(c).FillWidth().Padding(8, 2).Children(func() {
			if iconButton(c, iconPlus, "添加账号", components.ButtonGhost).Clicked() {
				s.accountModal = false
				s.editingID = 0
				s.showForm = true
				s.showSecret = false
				s.proxyMode = mail.ProxyInherit
				s.accountProxy.load(mail.Proxy{}, "")
			}
		})
		_ = t
	})
}

func (s *uiState) manageRow(c *gui.Context, id int64, glyph, color, title, sub string, unread int) {
	t := c.Theme()
	row := gui.Row(c).Key(fmt.Sprintf("manage-%d", id)).FillWidth().Padding(6, 8).
		Radius(6).Gap(8).AlignItems(gui.Center).Focusable().Cursor(gui.CursorPointer)
	if s.manageSelected == id {
		row.Background(t.Background.Mix(t.Accent, selectedMix))
	} else if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		if id == 0 {
			gui.Box(c).Size(28, 28).Radius(14).Center().Background(hexColor(color)).
				Children(func() { icon(c, iconLayers, 16, gui.RGBA(255, 255, 255, 1)) })
		} else {
			avatar(c, glyph, color, 28)
		}
		gui.Column(c).Grow(1).Gap(0).Children(func() {
			gui.Text(c, title).FontSize(fontBody).Bold().SingleLine()
			gui.Text(c, sub).FontSize(fontMeta).TextColor(t.TextMuted).SingleLine()
		})
		if unread > 0 {
			countBadge(c, unread, false)
		}
	})
	if row.Clicked() {
		s.manageSelected = id
		s.pendingDelete = 0
	}
}

func (s *uiState) accountModalDetail(c *gui.Context, stacked bool) {
	t := c.Theme()
	col := gui.Column(c).Gap(10)
	if stacked {
		col.FillWidth()
	} else {
		col.Grow(1)
	}
	col.Children(func() {
		if s.manageSelected == 0 {
			gui.Text(c, "统一收件箱").FontSize(fontBody).Bold()
			gui.Text(c, fmt.Sprintf("聚合 %d 个账号的收件箱，未读 %d 封。列表行带账号色条与域名尾标，回复自动用原邮件所属账号。",
				len(s.accounts), s.totalUnread())).FontSize(fontMeta).TextColor(t.TextMuted)
			if iconButton(c, iconInbox, "切换到统一收件箱", components.ButtonGhost).Clicked() {
				s.accountModal = false
				s.selectView(0)
			}
			return
		}
		v := s.accountView(s.manageSelected)
		if v == nil {
			gui.Text(c, "账号不存在").TextColor(t.TextMuted)
			return
		}
		set := v.Account.Settings
		gui.Row(c).Gap(10).AlignItems(gui.Center).Children(func() {
			name := set.DisplayName
			if name == "" {
				name = set.Email
			}
			avatar(c, strings.ToUpper(name[:1]), v.Color, 32)
			gui.Column(c).Grow(1).Gap(0).Children(func() {
				gui.Text(c, name).FontSize(fontBody).Bold().SingleLine()
				gui.Text(c, set.Email).FontSize(fontMeta).TextColor(t.TextMuted).SingleLine()
			})
		})
		gui.Column(c).Gap(4).Children(func() {
			gui.Text(c, "状态").FontSize(fontMeta).Bold().TextColor(t.TextMuted)
			gui.Text(c, accountStatusText(*v)).FontSize(fontMeta)
			gui.Text(c, fmt.Sprintf("未读 %d 封 · 凭据 %s", v.Unread, v.Account.SecretMask)).FontSize(fontMeta)
			gui.Text(c, "服务器").FontSize(fontMeta).Bold().TextColor(t.TextMuted)
			gui.Text(c, fmt.Sprintf("IMAP %s:%d · SMTP %s:%d", set.IMAPHost, set.IMAPPort, set.SMTPHost, set.SMTPPort)).
				FontSize(fontMeta).TextColor(t.TextMuted)
			gui.Text(c, "代理").FontSize(fontMeta).Bold().TextColor(t.TextMuted)
			gui.Text(c, proxySummary(set)).FontSize(fontMeta).TextColor(t.TextMuted)
		})
		gui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
			if iconButton(c, iconMail, "切换到该账号", components.ButtonGhost).Clicked() {
				s.accountModal = false
				s.selectView(v.Account.ID)
			}
			if iconButton(c, iconPen, "编辑", components.ButtonGhost).Clicked() {
				s.openEditAccount(*v)
			}
			enableLabel := "停用同步"
			if !v.Account.Enabled {
				enableLabel = "启用同步"
			}
			if components.Button(c, enableLabel, components.ButtonGhost).Clicked() {
				s.toggleAccountEnabled(*v)
			}
		})
		if v.Status.NeedsReauth {
			gui.Column(c).Gap(6).Children(func() {
				gui.Text(c, "OAuth 授权已失效，重新授权后恢复同步。").FontSize(fontMeta).TextColor(t.Danger)
				components.TextBox(c, &s.reauthSecret, components.TextBoxOptions{}).
					FillWidth().Placeholder("client_secret（如需）")
				if components.Button(c, "重新授权", components.ButtonGhost).Clicked() {
					s.reauthorize(v.Account.ID)
				}
			})
		}
		if s.pendingDelete == v.Account.ID {
			gui.Column(c).Gap(6).Children(func() {
				gui.Text(c, "删除将一并清除本地缓存与凭据，确认删除？").FontSize(fontMeta).TextColor(t.Danger)
				gui.Row(c).Gap(6).Children(func() {
					if components.Button(c, "确认删除", components.ButtonGhost).Clicked() {
						_ = s.app.Mailbox.DeleteAccount(context.Background(), v.Account.ID)
						s.pendingDelete = 0
						s.manageSelected = 0
						s.viewAccountID = 0
						s.refresh()
					}
					if components.Button(c, "取消", components.ButtonGhost).Clicked() {
						s.pendingDelete = 0
					}
				})
			})
		} else {
			hairline(c)
			gui.Text(c, "危险区").FontSize(fontMeta).Bold().TextColor(t.Danger)
			if iconButton(c, iconTrash, "删除账号", components.ButtonGhost).Clicked() {
				s.pendingDelete = v.Account.ID
			}
		}
	})
}

// openEditAccount prefills the account form for editing; saving goes
// through UpdateAccount (which re-tests the connection).
func (s *uiState) openEditAccount(v mailbox.AccountView) {
	set := v.Account.Settings
	s.editingID = v.Account.ID
	s.accountModal = false
	for _, p := range s.app.Mailbox.Presets() {
		if p.Kind == set.ProviderKind {
			s.presetName = p.Name
			s.appliedPreset = p.Name
			break
		}
	}
	s.email = set.Email
	s.displayName = set.DisplayName
	s.secret = ""
	s.showSecret = false
	s.imapHost, s.imapPort, s.imapSecurity = set.IMAPHost, strconv.Itoa(set.IMAPPort), set.IMAPSecurity
	s.smtpHost, s.smtpPort, s.smtpSecurity = set.SMTPHost, strconv.Itoa(set.SMTPPort), set.SMTPSecurity
	s.authKind = set.AuthKind
	s.proxyMode = set.ProxyMode
	if s.proxyMode == "" {
		s.proxyMode = mail.ProxyInherit
	}
	s.accountProxy.load(set.Proxy, v.Account.ProxyPasswordMask)
	s.formErr, s.formOK, s.formFolders = "", "", nil
	s.showForm = true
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
	label := folderLabel(f, s.viewAccountID == 0)
	row := centerRailRow(gui.Row(c).Key(key).FillWidth().Padding(6, 8).Radius(6).Gap(8).
		AlignItems(gui.Center).Focusable().Cursor(gui.CursorPointer).Label(label), narrow, 6)
	if narrow {
		row.Tooltip(label)
	}
	if selected {
		row.Background(t.Background.Mix(t.Accent, selectedMix))
	} else if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		iconColor := t.TextMuted
		if selected {
			iconColor = t.Accent
		}
		icon(c, folderIcon(f), 16, iconColor)
		if narrow && f.Unread > 0 {
			railDot(c, false)
		}
		if !narrow {
			label := gui.Text(c, label).Grow(1).SingleLine()
			if selected {
				label.Bold()
			}
			if f.Unread > 0 {
				countBadge(c, f.Unread, false)
			} else if f.Folder.Special == mail.SpecialDrafts && f.Total > 0 {
				gui.Text(c, strconv.Itoa(f.Total)).FontSize(fontMeta).TextColor(t.TextMuted)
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
	// Width comes from the Split divider (wide) or grows (narrow).
	col := gui.Column(c).FillHeight().FillWidth().Background(t.Surface)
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
		// List header, two rows (P19): title on its own line so the
		// count never squeezes it into truncation; the count is a
		// muted meta line below, 多选 stays top-right.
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
		gui.Column(c).FillWidth().Padding(12, 16, 8, 16).Gap(2).Children(func() {
			gui.Row(c).FillWidth().Gap(8).AlignItems(gui.Center).Children(func() {
				gui.Text(c, title).FontSize(fontTitle).Bold().SingleLine().Grow(1)
				if !s.showOutbox && !s.showPending {
					multiLabel := "多选"
					if s.multiSelect {
						multiLabel = "退出多选"
					}
					if components.Button(c, multiLabel, components.ButtonGhost).Clicked() {
						s.multiSelect = !s.multiSelect
						s.checked = map[int64]bool{}
					}
				}
			})
			gui.Text(c, countLabel).FontSize(fontMeta).TextColor(t.TextMuted).SingleLine()
		})
		if s.multiSelect && !s.showOutbox && !s.showPending {
			s.bulkBar(c)
		}
		if s.searchApplied != "" {
			s.searchFilters(c)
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
						FontSize(fontMeta).TextColor(t.TextMuted)
				} else {
					gui.Text(c, "这个文件夹是空的").Bold()
					gui.Text(c, "点右上「同步」拉取最新邮件。").FontSize(fontMeta).TextColor(t.TextMuted)
				}
			})
			return
		}
		if unsynced := s.selectedUnsyncedOlder(); unsynced > 0 && s.searchApplied == "" {
			gui.Text(c, fmt.Sprintf("还有 %d 封更早邮件未同步，后台回补中", unsynced)).
				FontSize(fontMeta).TextColor(t.TextMuted).Padding(0, 16, 6, 16)
		}
		gui.Scroll(c).Grow(1).FillWidth().Children(func() {
			gui.Column(c).FillWidth().Children(func() {
				for _, m := range messages {
					s.messageRow(c, m)
				}
				if len(messages) >= s.pageLimit() {
					gui.Row(c).FillWidth().Padding(10, 16).Children(func() {
						if components.Button(c, "加载更多", components.ButtonGhost).Clicked() {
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
		attachStyle := components.ButtonGhost
		if s.filterAttach {
			attachLabel = "有附件（已选）"
			attachStyle = components.ButtonSecondary
		}
		if components.Button(c, attachLabel, attachStyle).Clicked() {
			s.filterAttach = !s.filterAttach
			s.refresh()
		}
		daysLabel := map[int]string{0: "全部日期", 1: "近 1 天", 7: "近 7 天", 30: "近 30 天"}[s.filterDays]
		daysStyle := components.ButtonGhost
		if s.filterDays != 0 {
			daysStyle = components.ButtonSecondary
		}
		if components.Button(c, daysLabel, daysStyle).Clicked() {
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
		gui.Text(c, scope).FontSize(fontMeta)
	})
}

func (s *uiState) messageRow(c *gui.Context, m mailbox.Message) {
	t := c.Theme()
	selected := m.ID == s.selectedMsg
	row := gui.Row(c).Key(fmt.Sprintf("msg-%d", m.ID)).FillWidth().Padding(8, 16).
		Gap(8).Focusable().Cursor(gui.CursorPointer)
	if selected {
		row.Background(t.Background.Mix(t.Accent, selectedMix))
	} else if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		if s.multiSelect {
			if s.checked[m.ID] {
				gui.Box(c).Size(17, 17).Radius(4).Center().Background(t.Accent).
					Children(func() { icon(c, iconCheck, 12, t.AccentText) })
			} else {
				gui.Box(c).Size(17, 17).Radius(4).Border(1, t.Border)
			}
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
				gui.Text(c, fmtTime(m.Message.DateUnixMilli)).FontSize(fontMeta).
					TextColor(t.TextMuted).SingleLine()
			})
			subject := m.Message.Subject
			if subject == "" {
				subject = "（无主题）"
			}
			gui.Row(c).FillWidth().Gap(5).AlignItems(gui.Center).Children(func() {
				if m.Message.Flagged {
					icon(c, iconStarFill, 13, t.Accent)
				}
				subj := gui.Text(c, subject).Grow(1).SingleLine()
				if m.Message.Seen {
					subj.TextColor(t.TextMuted)
				}
				if m.Message.HasAttachments {
					icon(c, iconClip, 13, t.TextMuted)
				}
			})
			snippet := m.Message.Snippet
			if s.viewAccountID == 0 || s.searchApplied != "" {
				if _, domain, ok := strings.Cut(m.AccountEmail, "@"); ok {
					snippet += "  [" + domain + "]"
				}
			}
			gui.Text(c, snippet).FontSize(fontMeta).TextColor(t.TextMuted).SingleLine()
		})
	})
	// Right-click context menu (P19); opening it also selects the
	// message (see messageContextMenu) so the detail pane follows,
	// without opening the narrow-window detail overlay.
	row.ContextMenu(func(menu *gui.Menu) { s.messageContextMenu(menu, m) })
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
		gui.Column(c).FillWidth().Padding(16, 16, 0, 16).Gap(8).Children(func() {
			if narrow {
				if iconButton(c, iconBack, "返回列表", components.ButtonGhost).Clicked() {
					s.detailOpen = false
				}
			}
			subject := m.Message.Subject
			if subject == "" {
				subject = "（无主题）"
			}
			gui.Text(c, subject).FontSize(fontTitle).Bold()
			gui.Row(c).FillWidth().Gap(10).AlignItems(gui.Center).Wrap().Children(func() {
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
				avatar(c, glyph, color, 28)
				gui.Column(c).Grow(1).Gap(0).Children(func() {
					from := m.Message.FromName
					if from == "" {
						from = m.Message.FromAddr
					}
					gui.Text(c, from).Bold().SingleLine()
					gui.Text(c, fmt.Sprintf("%s · %s · 收至 %s",
						m.Message.FromAddr,
						time.UnixMilli(m.Message.DateUnixMilli).Format("2006-01-02 15:04"),
						m.AccountEmail)).FontSize(fontMeta).TextColor(t.TextMuted).SingleLine()
				})
				if iconButton(c, iconReply, "回复", components.ButtonGhost).Clicked() {
					s.openReply(m, false)
				}
			})
			s.detailOps(c, m)
			if m.Message.RemoteImages {
				gui.Row(c).FillWidth().Padding(8, 0).Gap(8).
					Background(t.Background.Mix(t.Accent, 0.07)).AlignItems(gui.Center).
					Children(func() {
						label := "已拦截远程图片（防追踪像素）"
						if m.Message.ImagesAllowed {
							label = "已放行远程图片"
						}
						icon(c, iconShield, 16, t.TextMuted)
						gui.Text(c, label).FontSize(fontMeta).Grow(1)
						btn := "显示图片"
						if m.Message.ImagesAllowed {
							btn = "重新拦截"
						}
						if components.Button(c, btn, components.ButtonGhost).Clicked() {
							_ = s.app.Mailbox.SetImagesAllowed(context.Background(),
								m.ID, !m.Message.ImagesAllowed)
							s.applyImageRules(!m.Message.ImagesAllowed)
							s.refresh()
						}
					})
			}
		})
		// Body: WebView fills the remaining height and scrolls
		// itself; plain-text fallback scrolls natively.
		if s.mailView != nil && !s.plainText {
			gui.Column(c).Grow(1).FillWidth().Padding(8, 16).Children(func() {
				s.bodyView(c, m)
			})
		} else {
			gui.Scroll(c).Grow(1).FillWidth().Children(func() {
				gui.Column(c).FillWidth().Padding(8, 16).Children(func() {
					s.bodyView(c, m)
				})
			})
		}
		if len(m.Message.Links) > 0 || len(m.Attachments) > 0 {
			gui.Scroll(c).FillWidth().MaxHeight(230).Children(func() {
				gui.Column(c).FillWidth().Padding(4, 16, 16, 16).Gap(8).Children(func() {
					if len(m.Message.Links) > 0 {
						gui.Column(c).FillWidth().Gap(4).Children(func() {
							gui.Text(c, "链接（真实域名）").FontSize(fontMeta).Bold().TextColor(t.TextMuted)
							for _, link := range m.Message.Links {
								label := link.Domain
								if link.Text != "" && link.Text != link.URL {
									label = link.Text + " → " + link.Domain
								}
								gui.Row(c).FillWidth().Gap(6).AlignItems(gui.Center).Children(func() {
									icon(c, iconLink, 13, t.TextMuted)
									gui.Text(c, label).FontSize(fontMeta).TextColor(t.TextMuted).Grow(1)
								})
							}
						})
					}
					if len(m.Attachments) > 0 {
						gui.Column(c).FillWidth().Gap(8).Children(func() {
							gui.Text(c, "附件").FontSize(fontMeta).Bold().TextColor(t.TextMuted)
							for _, att := range m.Attachments {
								s.attachmentCard(c, att)
							}
						})
					}
				})
			})
		}
	})
}

// attachmentCard is one attachment: metadata, download/save actions and
// image preview once downloaded.
func (s *uiState) attachmentCard(c *gui.Context, att mailbox.Attachment) {
	t := c.Theme()
	gui.Column(c).Key(fmt.Sprintf("att-%d", att.ID)).FillWidth().Padding(8, 0).
		Gap(6).Children(func() {
		hairline(c)
		gui.Row(c).FillWidth().Gap(8).AlignItems(gui.Center).Children(func() {
			icon(c, iconFile, 16, t.TextMuted)
			gui.Column(c).Grow(1).Gap(0).Children(func() {
				name := att.Meta.Filename
				if name == "" {
					name = "（未命名附件）"
				}
				gui.Text(c, name).FontSize(fontBody).SingleLine()
				gui.Text(c, fmt.Sprintf("%s · %s", fmtSize(att.Meta.Size), att.Meta.MimeType)).
					FontSize(fontMeta).TextColor(t.TextMuted).SingleLine()
			})
			if !att.Downloaded() {
				if components.Button(c, "下载", components.ButtonGhost).Clicked() {
					s.downloadAttachment(att.ID)
				}
			} else {
				if components.Button(c, "保存副本", components.ButtonGhost).Clicked() {
					s.saveAttachment(att)
				}
			}
		})
		if att.Downloaded() && strings.HasPrefix(att.Meta.MimeType, "image/") {
			if bitmap := s.previewBitmap(att); bitmap != nil {
				gui.Image(c, bitmap).MaxWidth(320).FillWidth()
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
		AuthKind: s.authKind, ProxyMode: s.proxyMode,
	}
	if s.proxyMode == mail.ProxyCustom {
		proxy, err := s.accountProxy.value()
		if err != nil {
			return mailbox.AccountInput{}, err
		}
		settings.Proxy = proxy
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
	editingID := s.editingID
	s.runAsync(func() {
		var account mailbox.Account
		var result mailbox.TestResult
		var err error
		if editingID != 0 {
			// Editing re-tests the connection inside UpdateAccount;
			// an empty secret keeps the stored credential.
			enabled := true
			if v := s.accountView(editingID); v != nil {
				enabled = v.Account.Enabled
			}
			account, err = s.app.Mailbox.UpdateAccount(context.Background(), editingID, input, enabled)
		} else {
			account, result, err = s.app.Mailbox.AddAccount(context.Background(), input)
		}
		apply := func() {
			s.busy = false
			if err != nil {
				s.formErr = err.Error()
				return
			}
			s.formFolders = result.Folders
			s.formOK = "账号已保存"
			s.secret = ""
			s.editingID = 0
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
	gui.Column(c).FillWidth().Padding(16).Gap(12).Children(func() {
		gui.Row(c).FillWidth().AlignItems(gui.Center).Children(func() {
			formTitle := "添加账号"
			if s.editingID != 0 {
				formTitle = "编辑账号"
			}
			gui.Text(c, formTitle).FontSize(fontBody).Bold().Grow(1)
			if components.Button(c, "收起", components.ButtonGhost).Clicked() {
				s.showForm = false
				s.editingID = 0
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
				if components.Button(c, label, components.ButtonGhost).Clicked() {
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

		s.accountProxySection(c)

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
					FontSize(fontMeta).TextColor(t.TextMuted)
			}
			oauthLabel := "OAuth 登录并保存"
			if s.busy {
				oauthLabel = "等待浏览器授权…"
			}
			if components.Button(c, oauthLabel, components.ButtonGhost).Clicked() {
				s.saveOAuthAccount()
			}
			gui.Text(c, "点后打开系统浏览器授权，完成后自动测试并保存；refresh token 加密存本机。").
				FontSize(fontMeta).TextColor(t.TextMuted)
		}
		if s.formErr != "" {
			gui.Text(c, s.formErr).TextColor(t.Danger)
		}
		if s.formOK != "" {
			gui.Text(c, s.formOK).TextColor(t.Success)
		}
		if len(s.formFolders) > 0 {
			gui.Column(c).Gap(2).Children(func() {
				gui.Text(c, "文件夹").FontSize(fontMeta).Bold().TextColor(t.TextMuted)
				for _, folder := range s.formFolders {
					label := folder.Name
					if folder.Special != "" {
						label += "（" + string(folder.Special) + "）"
					}
					gui.Text(c, label).FontSize(fontMeta).TextColor(t.TextMuted).SingleLine()
				}
			})
		}

		gui.Row(c).Gap(10).Children(func() {
			testLabel := "连接测试"
			saveLabel := "测试并保存"
			if s.busy {
				testLabel, saveLabel = "测试中…", "保存中…"
			}
			if components.Button(c, testLabel, components.ButtonGhost).Clicked() {
				s.testConnection()
			}
			if components.Button(c, saveLabel, components.ButtonGhost).Clicked() {
				s.saveAccount()
			}
		})
		gui.Text(c, "凭据加密保存在本机，界面只显示掩码。备份请拷贝整个数据目录（含 .secret.key）。").
			FontSize(fontMeta).TextColor(t.TextMuted)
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
			style := components.ButtonGhost
			if *value == option.mode {
				label = label + "（已选）"
				style = components.ButtonSecondary
			}
			if components.Button(c, label, style).Clicked() {
				*value = option.mode
			}
		}
	})
}

func field(c *gui.Context, label string, build func()) {
	t := c.Theme()
	gui.Column(c).Gap(4).Children(func() {
		gui.Text(c, label).FontSize(fontMeta).TextColor(t.TextMuted)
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
