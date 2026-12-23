package ui

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/egoist/mygo"
	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
)

// Run starts the desktop application and blocks until it quits.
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
			Content:   gui.View(state.view),
		})
		state.win = win
		// Startup: refresh once the window exists so the unread
		// badge is set from local state immediately.
		state.refresh()
	})
	mygo.App.Run()
	return nil
}
