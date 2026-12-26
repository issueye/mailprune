package ui

import (
	"testing"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
)

// P21: the overflow menu offers 检查更新 / 自动检查更新 even when
// the updater plugin was never registered (headless tests, and
// builds without update signing): rendering must not panic and
// the items stay inert.
func TestUpdateMenuEntryWithoutPlugin(t *testing.T) {
	if updaterReady.Load() {
		t.Skip("updater plugin registered by an earlier test")
	}
	if got := updateCheckLabel(); got != "检查更新…" {
		t.Fatalf("label = %q", got)
	}
	if automaticUpdateChecks() {
		t.Fatal("automatic checks reported on without the plugin")
	}
	checkForUpdates() // inert, must not panic
	toggleAutomaticUpdateChecks()

	a, err := app.New(app.Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	state := newUIState(a)
	tt := gui.NewTester(state.view, 1240, 820)
	tt.Frame()
	if err := tt.Click("更多设置"); err != nil {
		t.Fatalf("settings menu: %v; texts: %v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{"检查更新…", "自动检查更新"} {
		if !tt.HasText(want) {
			t.Fatalf("overflow menu missing %q; texts: %v", want, tt.Texts())
		}
	}
}
