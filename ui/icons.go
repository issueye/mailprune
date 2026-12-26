package ui

import (
	gui "github.com/egoist/mygo/ui"
	components "github.com/oneo-me/onevra/source/components"

	"github.com/learningdog1/mailprune/assets"
)

// logoBitmap is the brand mark ("纸飞机叶", P14) as a PNG: the
// colored-fill SVG renders as a black block through mygo's icon
// path on Windows (P16), so the header uses the raster logo —
// same geometry source as the tray/window icons, warm paper
// background baked in, reads the same in light and dark.
var logoBitmap = mustBitmap(assets.Logo128PNG)

func mustBitmap(data []byte) *gui.Bitmap {
	bitmap, err := gui.DecodeBitmap(data)
	if err != nil {
		panic(err)
	}
	return bitmap
}

// Linear SVG icons (24x24, stroke=currentColor so they follow the
// theme text color in light and dark). No emoji anywhere in the UI.
func svgIcon(paths string) *gui.SVG {
	return gui.MustParseSVG([]byte(
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">` +
			paths + `</svg>`))
}

func svgIconFilled(paths string) *gui.SVG {
	return gui.MustParseSVG([]byte(
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="currentColor" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">` +
			paths + `</svg>`))
}

var (
	iconInbox     = svgIcon(`<path d="M22 12h-6l-2 3h-4l-2-3H2"/><path d="M5.45 5.11 2 12v6a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2v-6l-3.45-6.89A2 2 0 0 0 16.76 4H7.24a2 2 0 0 0-1.79 1.11z"/>`)
	iconSend      = svgIcon(`<path d="m22 2-7 20-4-9-9-4Z"/><path d="M22 2 11 13"/>`)
	iconDraft     = svgIcon(`<path d="M12 20h9"/><path d="M16.5 3.5a2.12 2.12 0 0 1 3 3L7 19l-4 1 1-4Z"/>`)
	iconTrash     = svgIcon(`<path d="M3 6h18"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6"/><path d="M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/>`)
	iconJunk      = svgIcon(`<circle cx="12" cy="12" r="10"/><path d="m4.9 4.9 14.2 14.2"/>`)
	iconArchive   = svgIcon(`<rect x="2" y="3" width="20" height="5" rx="1"/><path d="M4 8v11a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8"/><path d="M10 12h4"/>`)
	iconFolder    = svgIcon(`<path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/>`)
	iconOutbox    = svgIcon(`<path d="M22 12h-6l-2 3h-4l-2-3H2"/><path d="M5.45 5.11 2 12v6a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2v-6l-3.45-6.89A2 2 0 0 0 16.76 4H7.24a2 2 0 0 0-1.79 1.11z"/><path d="M12 3v6"/><path d="m9 6 3-3 3 3"/>`)
	iconClock     = svgIcon(`<circle cx="12" cy="12" r="10"/><path d="M12 6v6l4 2"/>`)
	iconBell      = svgIcon(`<path d="M6 8a6 6 0 0 1 12 0c0 7 3 9 3 9H3s3-2 3-9"/><path d="M10.3 21a1.94 1.94 0 0 0 3.4 0"/>`)
	iconBellOff   = svgIcon(`<path d="M8.7 3A6 6 0 0 1 18 8c0 7 3 9 3 9H7"/><path d="M6.3 6.3C6.1 7.1 6 7.5 6 8c0 7-3 9-3 9h14"/><path d="M10.3 21a1.94 1.94 0 0 0 3.4 0"/><path d="m2 2 20 20"/>`)
	iconMoon      = svgIcon(`<path d="M12 3a6 6 0 0 0 9 9 9 9 0 1 1-9-9Z"/>`)
	iconPen       = svgIcon(`<path d="M17 3a2.85 2.83 0 1 1 4 4L7.5 20.5 2 22l1.5-5.5Z"/>`)
	iconSync      = svgIcon(`<path d="M21 12a9 9 0 1 1-2.64-6.36"/><path d="M21 3v6h-6"/>`)
	iconSearch    = svgIcon(`<circle cx="11" cy="11" r="8"/><path d="m21 21-4.3-4.3"/>`)
	iconStar      = svgIcon(`<path d="M12 2l3.09 6.26L22 9.27l-5 4.87 1.18 6.88L12 17.77l-6.18 3.25L7 14.14 2 9.27l6.91-1.01z"/>`)
	iconStarFill  = svgIconFilled(`<path d="M12 2l3.09 6.26L22 9.27l-5 4.87 1.18 6.88L12 17.77l-6.18 3.25L7 14.14 2 9.27l6.91-1.01z"/>`)
	iconClip      = svgIcon(`<path d="m21.44 11.05-9.19 9.19a6 6 0 0 1-8.49-8.49l8.57-8.57A4 4 0 1 1 18 8.84l-8.59 8.57a2 2 0 0 1-2.83-2.83l8.49-8.48"/>`)
	iconShield    = svgIcon(`<path d="M20 13c0 5-3.5 7.5-7.66 8.95a1 1 0 0 1-.67-.01C7.5 20.5 4 18 4 13V6a1 1 0 0 1 1-1c2 0 4.5-1.2 6.24-2.72a1.17 1.17 0 0 1 1.52 0C14.51 3.81 17 5 19 5a1 1 0 0 1 1 1z"/>`)
	iconLink      = svgIcon(`<path d="M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71"/><path d="M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71"/>`)
	iconFile      = svgIcon(`<path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/>`)
	iconReply     = svgIcon(`<path d="m9 17-5-5 5-5"/><path d="M20 18v-2a4 4 0 0 0-4-4H4"/>`)
	iconReplyAll  = svgIcon(`<path d="m7 17-5-5 5-5"/><path d="m12 17-5-5 5-5"/><path d="M22 18v-2a4 4 0 0 0-4-4H7"/>`)
	iconForward   = svgIcon(`<path d="m15 17 5-5-5-5"/><path d="M4 18v-2a4 4 0 0 1 4-4h12"/>`)
	iconChevron   = svgIcon(`<path d="m6 9 6 6 6-6"/>`)
	iconPlus      = svgIcon(`<path d="M5 12h14"/><path d="M12 5v14"/>`)
	iconGear      = svgIcon(`<circle cx="12" cy="12" r="3"/><path d="M12 2v3M12 19v3M2 12h3M19 12h3M4.9 4.9l2.2 2.2M16.9 16.9l2.2 2.2M19.1 4.9l-2.2 2.2M7.1 16.9l-2.2 2.2"/>`)
	iconCheck     = svgIcon(`<path d="M20 6 9 17l-5-5"/>`)
	iconX         = svgIcon(`<path d="M18 6 6 18"/><path d="m6 6 12 12"/>`)
	iconBack      = svgIcon(`<path d="m12 19-7-7 7-7"/><path d="M19 12H5"/>`)
	iconLayers    = svgIcon(`<path d="m12.83 2.18a2 2 0 0 0-1.66 0L2.6 6.08a1 1 0 0 0 0 1.83l8.58 3.91a2 2 0 0 0 1.66 0l8.58-3.9a1 1 0 0 0 0-1.83Z"/><path d="m22 17.65-9.17 4.16a2 2 0 0 1-1.66 0L2 17.65"/><path d="m22 12.65-9.17 4.16a2 2 0 0 1-1.66 0L2 12.65"/>`)
	iconMail      = svgIcon(`<rect x="2" y="4" width="20" height="16" rx="2"/><path d="m22 7-8.97 5.7a1.94 1.94 0 0 1-2.06 0L2 7"/>`)
	iconMore      = svgIcon(`<circle cx="5" cy="12" r="1.6"/><circle cx="12" cy="12" r="1.6"/><circle cx="19" cy="12" r="1.6"/>`)
	iconMinus     = svgIcon(`<path d="M5 12h14"/>`)
	iconSquare    = svgIcon(`<rect x="5" y="5" width="14" height="14" rx="2"/>`)
	iconRestore   = svgIcon(`<rect x="8" y="8" width="12" height="12" rx="2"/><path d="M16 8V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h2"/>`)
	iconText      = svgIcon(`<path d="M4 6h16"/><path d="M4 12h16"/><path d="M4 18h10"/>`)
	iconMove      = svgIcon(`<path d="M5 9l-3 3 3 3"/><path d="M9 5l3-3 3 3"/><path d="M15 19l-3 3-3-3"/><path d="M19 9l3 3-3 3"/><path d="M2 12h20"/><path d="M12 2v20"/>`)
	iconRailClose = svgIcon(`<rect x="3" y="4" width="18" height="16" rx="2"/><path d="M9 4v16"/><path d="m16 10-2 2 2 2"/>`)
	iconRailOpen  = svgIcon(`<rect x="3" y="4" width="18" height="16" rx="2"/><path d="M9 4v16"/><path d="m14 10 2 2-2 2"/>`)
	iconGlobe     = svgIcon(`<circle cx="12" cy="12" r="10"/><path d="M12 2a14.5 14.5 0 0 0 0 20 14.5 14.5 0 0 0 0-20"/><path d="M2 12h20"/>`)
)

// icon renders one SVG icon at size, in the given color.
func icon(c *gui.Context, svg *gui.SVG, size float32, color gui.Color) {
	gui.Icon(c, svg).Size(size, size).TextColor(color)
}

// iconButton is a onevra button with a leading SVG icon; label stays
// the accessible name and visible text.
func iconButton(c *gui.Context, svg *gui.SVG, label string, variant components.ButtonVariant) gui.Element {
	b := components.Button(c, "", variant)
	b.Label(label)
	b.Children(func() {
		gui.Row(c).Gap(6).AlignItems(gui.Center).Children(func() {
			gui.Icon(c, svg).Size(16, 16)
			components.Text(c, label).SingleLine()
		})
	})
	return b
}

// headerIconButton is a header button showing only its SVG icon
// (P22): no visible text, the label lives in the tooltip and the
// accessible name.
func headerIconButton(c *gui.Context, svg *gui.SVG, label string, variant components.ButtonVariant) gui.Element {
	b := components.Button(c, "", variant)
	b.Label(label)
	b.Tooltip(label)
	b.Children(func() {
		gui.Icon(c, svg).Size(18, 18)
	})
	return b
}
