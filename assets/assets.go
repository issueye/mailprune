// Package assets embeds the MailPrune logo ("纸飞机叶") in the
// sizes the UI, tray and window/Dock icons need. The files are
// generated from one geometry source by tools/genicon; regenerate
// with `go run ./tools/genicon` after changing the design.
package assets

import _ "embed"

// LogoSVG is the vector logo (512 viewBox, self-contained colors).
//
//go:embed logo.svg
var LogoSVG []byte

// LogoPNG is the 1024px raster logo for window/Dock icons.
//
//go:embed logo.png
var LogoPNG []byte

// Logo256PNG, Logo128PNG, Logo64PNG and Logo32PNG are the smaller
// raster sizes (tray icon uses 64px so HiDPI trays stay crisp).
//
//go:embed logo-256.png
var Logo256PNG []byte

//go:embed logo-128.png
var Logo128PNG []byte

//go:embed logo-64.png
var Logo64PNG []byte

//go:embed logo-32.png
var Logo32PNG []byte
