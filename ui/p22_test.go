package ui

import (
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gui "github.com/egoist/mygo/ui"

	"github.com/learningdog1/mailprune/internal/app"
)

// P22: header buttons are icon-only; names live in tooltips and
// accessible labels, so tester clicks by label keep working at
// wide and narrow widths and the overflow menu is not lost.
func TestP22HeaderIconOnlyButtons(t *testing.T) {
	// Source guard: the header row builds no text buttons.
	src, err := os.ReadFile("ui.go")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(src), "func (s *uiState) header(")
	end := strings.Index(string(src), "// rail is the left column")
	if start < 0 || end < 0 || end < start {
		t.Fatal("header function not found")
	}
	header := string(src)[start:end]
	if strings.Contains(header, "iconButton(c,") || strings.Contains(header, "components.Button(c,") {
		t.Fatal("header still builds text buttons")
	}
	for _, want := range []string{
		`headerIconButton(c, iconSearch, "搜索"`,
		`headerIconButton(c, iconX, "清除搜索"`,
		`headerIconButton(c, iconSync, syncLabel`,
		`headerIconButton(c, iconPen, "写邮件"`,
	} {
		if !strings.Contains(header, want) {
			t.Fatalf("header missing %q", want)
		}
	}
	chrome, err := os.ReadFile("chrome.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(chrome), `headerIconButton(c, iconMore, "更多设置"`) {
		t.Fatal("overflow button is not icon-only")
	}
	if !strings.Contains(string(chrome), ".Tooltip(ctl.label)") {
		t.Fatal("window controls missing tooltip")
	}

	a, err := app.New(app.Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	state := newUIState(a)
	for _, size := range []struct {
		name string
		w, h int
	}{
		{"wide", 1240, 820},
		{"narrow", 720, 820},
	} {
		tt := gui.NewTester(state.view, size.w, size.h)
		tt.Frame()
		for _, want := range []string{"搜索", "同步", "写邮件", "更多设置", "最小化", "最大化", "关闭窗口"} {
			if !tt.HasText(want) {
				t.Fatalf("%s header missing label %q; texts: %v", size.name, want, tt.Texts())
			}
		}
		if dir := os.Getenv("MAILPRUNE_SHOT_DIR"); dir != "" {
			f, err := os.Create(filepath.Join(dir, "mailprune-header-"+size.name+".png"))
			if err != nil {
				t.Fatal(err)
			}
			if err := png.Encode(f, tt.Image()); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}
		// Menu entry survives icon-only at both widths.
		if err := tt.Click("更多设置"); err != nil {
			t.Fatalf("%s settings menu: %v; texts: %v", size.name, err, tt.Texts())
		}
		tt.Frame()
		if !tt.HasText("检查更新…") {
			t.Fatalf("%s overflow menu lost items; texts: %v", size.name, tt.Texts())
		}
	}
}
