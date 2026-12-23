package ui

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/url"
	"strings"

	"github.com/egoist/mygo"
	gui "github.com/egoist/mygo/ui"
	components "github.com/oneo-me/onevra/source/components"

	"github.com/learningdog1/mailprune/internal/config"
	"github.com/learningdog1/mailprune/internal/mailbox"
)

// P11 chrome: frameless window with a self-drawn title bar merged
// into the header, overflow menus, WebView body, system tray.

// windowControls draws minimize/maximize/close at the title bar's
// right edge. Close hides to the tray when close-to-tray is on.
func (s *uiState) windowControls(c *gui.Context) {
	t := c.Theme()
	maxIcon, maxLabel := iconSquare, "最大化"
	if s.win != nil && s.win.IsMaximized() {
		maxIcon, maxLabel = iconRestore, "还原"
	}
	for _, ctl := range []struct {
		svg   *gui.SVG
		label string
		fn    func()
	}{
		{iconMinus, "最小化", func() {
			if s.win != nil {
				s.win.Minimize()
			}
		}},
		{maxIcon, maxLabel, func() {
			if s.win != nil {
				s.win.ToggleMaximize()
			}
		}},
		{iconX, "关闭窗口", func() { s.requestClose() }},
	} {
		ctl := ctl
		b := gui.ButtonBase(c).Label(ctl.label).Padding(7, 10).Radius(7)
		if b.Hovered() {
			b.Background(t.SurfaceHover)
		}
		b.Children(func() { icon(c, ctl.svg, 14, t.TextMuted) })
		if b.Clicked() {
			ctl.fn()
		}
	}
}

// requestClose is the title-bar close button and the window's
// OnClose path: hide to the tray unless quitting for real.
func (s *uiState) requestClose() {
	if s.win == nil {
		return
	}
	if s.closeToTray && !s.quitting && s.tray != nil {
		s.win.Hide()
		s.note = "已最小化到托盘，托盘菜单可退出"
		return
	}
	s.quitting = true
	s.win.Close()
}

// headerOverflow is the top bar's 更多 menu: notification, quiet
// hours, theme and close-to-tray switches live here so the bar
// itself never overflows.
func (s *uiState) headerOverflow(c *gui.Context) {
	more := iconButton(c, iconMore, "更多设置", components.ButtonSecondary)
	more.PopoverMenuButton(func(m *gui.Menu) {
		notifyLabel := "通知开"
		if !s.app.Mailbox.NotifyPrefs.Enabled {
			notifyLabel = "通知关"
		}
		if m.Item(notifyLabel).Checked(s.app.Mailbox.NotifyPrefs.Enabled).Chosen() {
			s.toggleNotifications()
		}
		quietLabel := "勿扰开"
		if !s.app.Mailbox.NotifyPrefs.QuietHours {
			quietLabel = "勿扰关"
		}
		if m.Item(quietLabel).Checked(s.app.Mailbox.NotifyPrefs.QuietHours).Chosen() {
			s.toggleQuietHours()
		}
		themeLabel := "深色"
		if s.dark {
			themeLabel = "浅色"
		}
		if m.Item(themeLabel).Chosen() {
			s.dark = !s.dark
			s.mailViewKey = "" // re-render body in the new theme
		}
		m.Separator()
		if m.Item("关闭窗口最小化到托盘").Checked(s.closeToTray).Chosen() {
			s.closeToTray = !s.closeToTray
			v := s.closeToTray
			_ = s.app.Cfg.Update(func(snap *config.Snapshot) { snap.CloseToTray = &v })
		}
		if m.Item("账号管理").Chosen() {
			s.accountModal = true
		}
	}, gui.PopoverMenuButtonOptions{At: gui.AnchorBottomEnd, Self: gui.AnchorTopEnd})
}

// bodyView renders the message body: sanitized HTML in the WebView
// when available, plain text otherwise or when toggled.
func (s *uiState) bodyView(c *gui.Context, m *mailbox.Message) {
	t := c.Theme()
	if s.mailView == nil || s.plainText {
		body := m.Message.BodyText
		switch {
		case s.bodyLoading && !m.Message.BodyFetched:
			body = "正文拉取中…"
		case !m.Message.BodyFetched:
			body = "（正文尚未拉取，联网后自动补齐；已同步邮件断网可读）"
		case strings.TrimSpace(body) == "":
			body = "（无正文）"
		}
		if s.mailView == nil && m.Message.BodyHTML != "" {
			body += "\n\n（系统 WebView 不可用，显示纯文本）"
		}
		gui.Text(c, body).FillWidth()
		return
	}
	key := fmt.Sprintf("%d|%v|%v|%d", m.ID, m.Message.ImagesAllowed, s.dark, len(m.Message.BodyHTML)+len(m.Message.BodyText))
	if key != s.mailViewKey {
		s.mailViewKey = key
		doc := mailbox.RenderMailDocument(m.Message.BodyHTML, m.Message.BodyText,
			m.Message.ImagesAllowed, s.dark)
		s.mailView.Page().LoadHTML(doc, "about:blank")
	}
	gui.WebView(c, s.mailView).Grow(1).MinHeight(260).FillWidth().
		Radius(8).Border(1, t.Border)
}

// setupWebView creates the untrusted body WebView: no Go bridge,
// navigation intercepted to the system browser, content rules block
// scripts and (until allowed per message) remote images on top of
// the sanitizer + CSP.
func (s *uiState) setupWebView(win *mygo.Window) {
	if !mygo.WebViewAvailable() {
		return
	}
	wv, err := win.NewWebView(mygo.WebViewOptions{
		BackgroundColor: "#fffdf8",
		Page:            mygo.PageOptions{Untrusted: true},
	})
	if err != nil {
		return
	}
	s.mailView = wv
	wv.Page().OnWillNavigate(func(e *mygo.NavigateEvent) {
		if e.URL == "" || e.URL == "about:blank" || strings.HasPrefix(e.URL, "data:") {
			return
		}
		e.PreventDefault()
		if u, err := url.Parse(e.URL); err == nil &&
			(u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "mailto") {
			go func() { _ = mygo.Shell.OpenExternal(e.URL) }()
		}
	})
	go func() {
		block, err1 := mygo.CompileContentRules("mailprune-mail-block",
			`[{"trigger":{"url-filter":"^https?://","resource-type":["image"]},"action":{"type":"block"}},`+
				`{"trigger":{"url-filter":".*","resource-type":["script"]},"action":{"type":"block"}}]`)
		allow, err2 := mygo.CompileContentRules("mailprune-mail-allow-images",
			`[{"trigger":{"url-filter":".*","resource-type":["script"]},"action":{"type":"block"}}]`)
		if err1 == nil && err2 == nil {
			s.mailRulesBlock, s.mailRulesAllow = block, allow
			wv.Page().SetContentRules(block)
		}
	}()
}

// applyImageRules switches content rules with the per-message
// remote-image choice and forces a body reload.
func (s *uiState) applyImageRules(allowed bool) {
	if s.mailView == nil {
		return
	}
	if allowed && s.mailRulesAllow != nil {
		s.mailView.Page().SetContentRules(s.mailRulesAllow)
	} else if !allowed && s.mailRulesBlock != nil {
		s.mailView.Page().SetContentRules(s.mailRulesBlock)
	}
	s.mailViewKey = ""
}

// trayIconPNG draws the tray icon: terracotta rounded square, white M.
func trayIconPNG() []byte {
	const n = 32
	img := image.NewRGBA(image.Rect(0, 0, n, n))
	terra := color.RGBA{0xc0, 0x56, 0x2f, 0xff}
	white := color.RGBA{0xff, 0xff, 0xff, 0xff}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			// Rounded corners.
			cx, cy := x, y
			if cx > n/2 {
				cx = n - 1 - cx
			}
			if cy > n/2 {
				cy = n - 1 - cy
			}
			if cx < 6 && cy < 6 && (6-cx)*(6-cx)+(6-cy)*(6-cy) > 36 {
				continue
			}
			img.Set(x, y, terra)
		}
	}
	// M: two stems and a V, 3px strokes.
	for y := 8; y < 24; y++ {
		for _, x := range []int{7, 8, 9, 22, 23, 24} {
			img.Set(x, y, white)
		}
	}
	for i := 0; i < 7; i++ {
		for _, dx := range []int{0, 1} {
			img.Set(10+i+dx, 9+i, white)
			img.Set(21-i-dx, 9+i, white)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// trayMenu builds the tray menu; the unread item is kept so its
// label can follow the badge.
func (s *uiState) trayMenu() *mygo.Menu {
	s.trayUnreadItem = &mygo.MenuItem{Label: s.trayUnreadLabel(), Disabled: true}
	return mygo.NewMenu([]*mygo.MenuItem{
		{Label: "打开主窗口", Click: func(*mygo.MenuItem, *mygo.Window) { s.showWindow() }},
		s.trayUnreadItem,
		{Label: "立即同步", Click: func(*mygo.MenuItem, *mygo.Window) {
			if s.win != nil {
				s.win.Update(func() { s.syncNow() })
			}
		}},
		mygo.Separator(),
		{Label: "退出 MailPrune", Click: func(*mygo.MenuItem, *mygo.Window) {
			s.quitting = true
			mygo.App.Quit()
		}},
	})
}

func (s *uiState) trayUnreadLabel() string {
	if n := s.totalUnread(); n > 0 {
		return fmt.Sprintf("未读 %d 封", n)
	}
	return "没有未读邮件"
}

func (s *uiState) showWindow() {
	if s.win == nil {
		return
	}
	s.win.Show()
	s.win.Focus()
	s.win.Update(func() { s.refresh() })
}

// updateTray syncs tooltip/title/menu with the unread badge.
func (s *uiState) updateTray() {
	if s.tray == nil {
		return
	}
	n := s.totalUnread()
	s.tray.SetToolTip("MailPrune — " + s.trayUnreadLabel())
	if n > 0 {
		s.tray.SetTitle(fmt.Sprintf("%d", n))
	} else {
		s.tray.SetTitle("")
	}
	if s.trayUnreadItem != nil {
		s.trayUnreadItem.SetLabel(s.trayUnreadLabel())
	}
}

// setupTray creates the tray icon and menu (called in WhenReady).
func (s *uiState) setupTray() {
	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID:      "mailprune",
		Icon:    trayIconPNG(),
		ToolTip: "MailPrune",
		Menu:    s.trayMenu(),
	})
	if err != nil {
		return // no tray on this desktop: close-to-tray degrades to close
	}
	s.tray = tray
	s.updateTray()
}
