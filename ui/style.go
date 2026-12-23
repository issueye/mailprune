package ui

import (
	"strconv"

	gui "github.com/egoist/mygo/ui"
)

// P13 minimal style tokens: three font tiers, hairline separation,
// shallow badges. Terracotta solid is reserved for 写邮件/发送 only.
const (
	fontTitle = 16 // pane/modal/detail titles
	fontBody  = 13 // primary text, form labels' values
	fontMeta  = 11 // timestamps, counts, hints (TextMuted, readable)

	// selectedMix is the shallow terracotta wash for selected rows.
	selectedMix = 0.08
)

// countBadge is the weakened unread/pending count: shallow tinted
// pill with small accent text instead of a solid block. Danger
// variant for conflicts.
func countBadge(c *gui.Context, n int, danger bool) {
	t := c.Theme()
	fg, bg := t.Accent, t.Background.Mix(t.Accent, 0.12)
	if danger {
		fg, bg = t.Danger, t.Background.Mix(t.Danger, 0.12)
	}
	gui.Box(c).Padding(0, 6).Radius(8).Background(bg).Children(func() {
		gui.Text(c, strconv.Itoa(n)).FontSize(fontMeta).TextColor(fg)
	})
}

// hairline is a 1px divider in the theme border color.
func hairline(c *gui.Context) {
	t := c.Theme()
	gui.Box(c).FillWidth().Height(1).Background(t.Border)
}

// vHairline is the vertical counterpart: 1px wide, full height.
func vHairline(c *gui.Context) {
	t := c.Theme()
	gui.Box(c).Width(1).FillHeight().Background(t.Border)
}

// centerRailRow centers a collapsed-rail row's icon group in the
// icon rail's width (P16): no horizontal padding, main-axis
// centering, tighter gap so the unread dot hugs the icon.
func centerRailRow(row gui.Element, narrow bool, vPad float32) gui.Element {
	if narrow {
		row.Justify(gui.Center).Padding(vPad, 0).Gap(4)
	}
	return row
}
