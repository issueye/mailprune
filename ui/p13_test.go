package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMinimalStyleInvariants pins P13: terracotta-solid primary is
// reserved for 写邮件/发送, badges are shallow (no solid accent/danger
// pills), and font sizes go through the three tiers.
func TestMinimalStyleInvariants(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	primary := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		primary += strings.Count(src, "components.ButtonPrimary")
		if strings.Contains(src, "Radius(9).Background(t.Accent)") ||
			strings.Contains(src, "Radius(9).Background(t.Danger)") {
			t.Errorf("%s: solid badge pill remains; use countBadge", file)
		}
		for _, size := range []string{"FontSize(10)", "FontSize(12)", "FontSize(15)",
			"FontSize(17)", "FontSize(19)", "FontSize(20)"} {
			if strings.Contains(src, size) {
				t.Errorf("%s: %s outside font tiers (fontTitle/fontBody/fontMeta)", file, size)
			}
		}
	}
	if primary != 2 {
		t.Errorf("ButtonPrimary uses = %d, want 2 (写邮件/发送)", primary)
	}
}
