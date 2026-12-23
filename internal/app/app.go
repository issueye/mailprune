// Package app is the composition root: paths, config, secretbox, store,
// provider adapter and mailbox service, wired once.
package app

import (
	"fmt"
	"os"

	"github.com/learningdog1/mailprune/internal/config"
	"github.com/learningdog1/mailprune/internal/logging"
	"github.com/learningdog1/mailprune/internal/mailbox"
	"github.com/learningdog1/mailprune/internal/paths"
	"github.com/learningdog1/mailprune/internal/provider"
	"github.com/learningdog1/mailprune/internal/secretbox"
	"github.com/learningdog1/mailprune/internal/store"
)

// Options configures the app. Tester overrides the protocol adapter (tests).
type Options struct {
	DataDir string
	Tester  provider.Tester
	Syncer  provider.Syncer
}

// App owns everything the process needs while it runs.
type App struct {
	Cfg     *config.Store
	Store   *store.Store
	Mailbox *mailbox.Service
	Log     *logging.Logger
	Dirs    paths.Dirs
}

// New opens configuration and storage and wires the services.
func New(opts Options) (*App, error) {
	dirs := paths.Resolve(opts.DataDir)
	for _, dir := range []string{dirs.Data, dirs.Logs, dirs.Attachments} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("app: create %s: %w", dir, err)
		}
	}
	cfg, err := config.Open(dirs.Config)
	if err != nil {
		return nil, err
	}
	log := logging.New(dirs.LogFile, logging.ParseLevel(cfg.Get().LogLevel))
	box, err := secretbox.Open(dirs.SecretKey)
	if err != nil {
		log.Close()
		return nil, err
	}
	st, err := store.Open(dirs.DB, box)
	if err != nil {
		log.Close()
		return nil, err
	}
	generic := provider.NewGeneric()
	tester := opts.Tester
	if tester == nil {
		tester = generic
	}
	syncer := opts.Syncer
	if syncer == nil {
		syncer = generic
	}
	service := mailbox.New(st, tester, syncer, log)
	service.AttachmentsDir = dirs.Attachments
	snap := cfg.Get()
	service.NotifyPrefs = mailbox.NotifyPrefs{
		Enabled: snap.NotificationsEnabled(), QuietHours: snap.QuietHoursEnabled(),
		QuietStart: snap.QuietStart, QuietEnd: snap.QuietEnd,
	}
	return &App{
		Cfg:     cfg,
		Store:   st,
		Mailbox: service,
		Log:     log,
		Dirs:    dirs,
	}, nil
}

// Close releases the store and the logger.
func (a *App) Close() {
	a.Mailbox.Stop()
	a.Store.Close()
	a.Log.Close()
}
