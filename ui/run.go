package ui

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/egoist/mygo"
	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/assets"
	"github.com/learningdog1/mailprune/internal/app"
)

// Run starts the desktop application and blocks until it quits.
// The window is frameless with a self-drawn title bar (P11);
// closing it hides to the system tray unless the user quits from
// the tray menu or disabled close-to-tray.
func Run() error {
	if !mygo.App.RequestSingleInstanceLock() {
		return nil
	}
	userData, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		return fmt.Errorf("desktop: resolve user data directory: %w", err)
	}
	a, err := app.New(app.Options{DataDir: filepath.Join(userData, "data")})
	if err != nil {
		return err
	}
	defer a.Close()

	a.Mailbox.Start(context.Background())
	state := newUIState(a)
	mygo.App.WhenReady(func() {
		win := mygo.NewWindow(mygo.WindowOptions{
			Title:     "MailPrune",
			Width:     1240,
			Height:    820,
			MinWidth:  720,
			MinHeight: 560,
			Frameless: true,
			Content:   gui.View(state.view),
		})
		state.win = win
		// Window/taskbar icon (Windows/Linux) and Dock icon (macOS).
		_ = win.SetIcon(assets.LogoPNG)
		_ = mygo.App.Dock.SetIcon(assets.LogoPNG)
		win.OnClose(func(e *mygo.CloseEvent) {
			if state.closeToTray && !state.quitting && state.tray != nil {
				e.PreventDefault()
				win.Hide()
			}
		})
		state.setupTray()
		state.setupWebView(win)
		// Startup: refresh once the window exists so the unread
		// badge is set from local state immediately.
		state.refresh()
		win.Invalidate()
	})
	mygo.App.Run()
	return nil
}
