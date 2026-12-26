package ui

import (
	"sync/atomic"

	"github.com/egoist/mygo/plugins/updater"
)

// Auto-update entry points (P21, docs/08-auto-update.md). The
// updater plugin panics when its API is called before mygo.Use
// registers it, which headless UI tests never do; updaterReady
// guards every call so the overflow menu renders regardless.

var updaterReady atomic.Bool

// updateCheckLabel is the overflow menu's check item, naming the
// newer version once a background check found one.
func updateCheckLabel() string {
	if updaterReady.Load() {
		if v := updater.AvailableVersion(); v != "" {
			return "检查更新…（新版 " + v + "）"
		}
	}
	return "检查更新…"
}

func checkForUpdates() {
	if updaterReady.Load() {
		updater.CheckForUpdates()
	}
}

func automaticUpdateChecks() bool {
	return updaterReady.Load() && updater.AutomaticChecks()
}

func toggleAutomaticUpdateChecks() {
	if updaterReady.Load() {
		updater.SetAutomaticChecks(!updater.AutomaticChecks())
	}
}
