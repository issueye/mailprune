// Command genicon renders the MailPrune logo ("纸飞机叶": terracotta
// paper plane + sage leaf on warm paper) from one geometry source
// into assets/logo.svg, multi-size PNGs and assets/logo.ico, and can
// emit a Windows .syso resource object embedding the icon so plain
// `go build` produces an exe with the app icon (no external tools).
//
// Usage:
//
//	go run ./tools/genicon                 # regenerate assets/
//	go run ./tools/genicon -syso amd64 -o cmd/mail-desktop/mailprune_windows_amd64.syso
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type point struct{ x, y float64 }

type shape struct {
	pts  []point
	fill color.RGBA
}

// Geometry in a 512x512 viewBox, simplified from the chosen design:
// plane nose to the left, tail fin at the bottom, leaf top-right.
var (
	paper     = color.RGBA{0xfa, 0xf3, 0xe3, 0xff}
	terra     = color.RGBA{0xc0, 0x56, 0x2f, 0xff}
	terraDark = color.RGBA{0xa8, 0x48, 0x1f, 0xff}
	terraDeep = color.RGBA{0x8f, 0x3c, 0x1a, 0xff}
	sage      = color.RGBA{0x7f, 0xa3, 0x83, 0xff}
	sageDark  = color.RGBA{0x5d, 0x7f, 0x63, 0xff}
)

// plane facets, back to front.
var facets = []shape{
	// upper wing
	{[]point{{88, 238}, {404, 124}, {268, 288}}, terra},
	// right/lower wing
	{[]point{{404, 124}, {322, 410}, {268, 288}}, terraDark},
	// bottom fin
	{[]point{{268, 288}, {322, 410}, {208, 350}}, terra},
	{[]point{{208, 350}, {268, 288}, {196, 430}}, terraDeep},
}

// leaf outline sampled from two cubic beziers, plus its vein.
func leafPoints() []point {
	cubic := func(p0, p1, p2, p3 point, n int) []point {
		var out []point
		for i := 0; i <= n; i++ {
			t := float64(i) / float64(n)
			u := 1 - t
			out = append(out, point{
				u*u*u*p0.x + 3*u*u*t*p1.x + 3*u*t*t*p2.x + t*t*t*p3.x,
				u*u*u*p0.y + 3*u*u*t*p1.y + 3*u*t*t*p2.y + t*t*t*p3.y,
			})
		}
		return out
	}
	top := point{410, 36}   // leaf tip
	base := point{398, 204} // leaf base, overlapping the plane
	pts := cubic(base, point{330, 158}, point{332, 66}, top, 24)
	pts = append(pts, cubic(top, point{478, 70}, point{476, 156}, base, 24)...)
	// Tilt the leaf toward the top-right like the reference design.
	for i, p := range pts {
		pts[i] = rotate(p, base, -0.32)
	}
	return pts
}

var vein = func() []point {
	pts := []point{{398, 204}, {402, 150}, {406, 96}, {410, 44}, {428, 22}}
	for i, p := range pts {
		pts[i] = rotate(p, point{398, 204}, -0.32)
	}
	return pts
}()

func rotate(p, around point, rad float64) point {
	cos, sin := math.Cos(rad), math.Sin(rad)
	dx, dy := p.x-around.x, p.y-around.y
	return point{around.x + dx*cos - dy*sin, around.y + dx*sin + dy*cos}
}

func inPolygon(p point, poly []point) bool {
	inside := false
	for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
		a, b := poly[i], poly[j]
		if (a.y > p.y) != (b.y > p.y) &&
			p.x < (b.x-a.x)*(p.y-a.y)/(b.y-a.y)+a.x {
			inside = !inside
		}
	}
	return inside
}

func distToSegment(p, a, b point) float64 {
	dx, dy := b.x-a.x, b.y-a.y
	t := ((p.x-a.x)*dx + (p.y-a.y)*dy) / (dx*dx + dy*dy)
	t = math.Max(0, math.Min(1, t))
	return math.Hypot(p.x-(a.x+t*dx), p.y-(a.y+t*dy))
}

// render rasterizes the logo at size px with 4x4 supersampling.
func render(size int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	leaf := leafPoints()
	const ss = 4
	scale := 512.0 / float64(size)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var r, g, b, a float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					p := point{
						(float64(x) + (float64(sx)+0.5)/ss) * scale,
						(float64(y) + (float64(sy)+0.5)/ss) * scale,
					}
					c := sample(p, leaf)
					r += float64(c.R) * float64(c.A) / 255
					g += float64(c.G) * float64(c.A) / 255
					b += float64(c.B) * float64(c.A) / 255
					a += float64(c.A)
				}
			}
			n := float64(ss * ss)
			alpha := a / n
			if alpha == 0 {
				continue
			}
			img.SetRGBA(x, y, color.RGBA{
				uint8(r / n * 255 / alpha), uint8(g / n * 255 / alpha),
				uint8(b / n * 255 / alpha), uint8(alpha),
			})
		}
	}
	return img
}

func sample(p point, leaf []point) color.RGBA {
	// Warm-paper rounded square background (radius 112).
	const rad = 112.0
	cx := math.Max(rad, math.Min(512-rad, p.x))
	cy := math.Max(rad, math.Min(512-rad, p.y))
	if math.Hypot(p.x-cx, p.y-cy) > rad {
		return color.RGBA{}
	}
	c := paper
	for _, f := range facets {
		if inPolygon(p, f.pts) {
			c = f.fill
		}
	}
	if inPolygon(p, leaf) {
		c = sage
		for i := 0; i+1 < len(vein); i++ {
			if distToSegment(p, vein[i], vein[i+1]) < 5 {
				c = sageDark
			}
		}
	}
	return c
}

func pngBytes(size int) []byte {
	var buf bytes.Buffer
	_ = png.Encode(&buf, render(size))
	return buf.Bytes()
}

func pointsAttr(pts []point) string {
	parts := make([]string, len(pts))
	for i, p := range pts {
		parts[i] = fmt.Sprintf("%.0f,%.0f", p.x, p.y)
	}
	return strings.Join(parts, " ")
}

func hex(c color.RGBA) string {
	return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B)
}

func svg() string {
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512">` + "\n")
	fmt.Fprintf(&b, "  <rect width=\"512\" height=\"512\" rx=\"112\" fill=\"%s\"/>\n", hex(paper))
	for _, f := range facets {
		fmt.Fprintf(&b, "  <polygon points=\"%s\" fill=\"%s\"/>\n", pointsAttr(f.pts), hex(f.fill))
	}
	fmt.Fprintf(&b, "  <polygon points=\"%s\" fill=\"%s\"/>\n", pointsAttr(leafPoints()), hex(sage))
	fmt.Fprintf(&b, "  <polyline points=\"%s\" fill=\"none\" stroke=\"%s\" stroke-width=\"10\" stroke-linecap=\"round\"/>\n",
		pointsAttr(vein), hex(sageDark))
	b.WriteString("</svg>\n")
	return b.String()
}

var iconSizes = []int{16, 24, 32, 48, 64, 128, 256}

// ico packs PNG payloads at iconSizes into an .ico file.
func ico() []byte {
	images := make([][]byte, len(iconSizes))
	for i, s := range iconSizes {
		images[i] = pngBytes(s)
	}
	var buf bytes.Buffer
	le := binary.LittleEndian
	_ = binary.Write(&buf, le, [3]uint16{0, 1, uint16(len(images))})
	offset := 6 + 16*len(images)
	for i, img := range images {
		dim := byte(iconSizes[i])
		if iconSizes[i] >= 256 {
			dim = 0
		}
		buf.Write([]byte{dim, dim, 0, 0})
		_ = binary.Write(&buf, le, [2]uint16{1, 32})
		_ = binary.Write(&buf, le, uint32(len(img)))
		_ = binary.Write(&buf, le, uint32(offset))
		offset += len(img)
	}
	for _, img := range images {
		buf.Write(img)
	}
	return buf.Bytes()
}

// syso builds a COFF object with RT_ICON/RT_GROUP_ICON resources so
// the Go linker embeds the icon into the Windows executable.
func syso(arch string) ([]byte, error) {
	machineReloc := map[string][2]uint16{
		"amd64": {0x8664, 0x0003},
		"arm64": {0xaa64, 0x0002},
	}
	mr, ok := machineReloc[arch]
	if !ok {
		return nil, fmt.Errorf("unsupported arch %q", arch)
	}
	images := make([][]byte, len(iconSizes))
	for i, s := range iconSizes {
		images[i] = pngBytes(s)
	}
	var group bytes.Buffer
	le := binary.LittleEndian
	_ = binary.Write(&group, le, [3]uint16{0, 1, uint16(len(images))})
	for i, img := range images {
		dim := byte(iconSizes[i])
		if iconSizes[i] >= 256 {
			dim = 0
		}
		group.Write([]byte{dim, dim, 0, 0})
		_ = binary.Write(&group, le, [2]uint16{1, 32})
		_ = binary.Write(&group, le, uint32(len(img)))
		_ = binary.Write(&group, le, uint16(i+1))
	}
	res := map[uint16]map[uint16][]byte{3: {}, 14: {1: group.Bytes()}}
	for i, img := range images {
		res[3][uint16(i+1)] = img
	}
	types := []uint16{3, 14}
	sort.Slice(types, func(i, j int) bool { return types[i] < types[j] })
	dirSize := func(n int) int { return 16 + 8*n }
	size := dirSize(len(types))
	count := 0
	for _, t := range types {
		size += dirSize(len(res[t])) + len(res[t])*dirSize(1)
		count += len(res[t])
	}
	entriesAt := size
	dataAt := entriesAt + 16*count
	raw := make([]byte, dataAt)
	dir := func(at, n int) { le.PutUint16(raw[at+14:], uint16(n)) }
	var relocs []uint32
	var data bytes.Buffer
	dir(0, len(types))
	next := dirSize(len(types))
	entry := entriesAt
	for i, t := range types {
		le.PutUint32(raw[16+8*i:], uint32(t))
		le.PutUint32(raw[16+8*i+4:], uint32(next)|0x80000000)
		ids := make([]int, 0, len(res[t]))
		for id := range res[t] {
			ids = append(ids, int(id))
		}
		sort.Ints(ids)
		idDir := next
		dir(idDir, len(ids))
		next += dirSize(len(ids))
		for j, id := range ids {
			le.PutUint32(raw[idDir+16+8*j:], uint32(id))
			le.PutUint32(raw[idDir+16+8*j+4:], uint32(next)|0x80000000)
			dir(next, 1)
			le.PutUint32(raw[next+16:], 0x0409) // en-US
			le.PutUint32(raw[next+20:], uint32(entry))
			next += dirSize(1)
			for data.Len()%8 != 0 {
				data.WriteByte(0)
			}
			le.PutUint32(raw[entry:], uint32(dataAt+data.Len()))
			le.PutUint32(raw[entry+4:], uint32(len(res[t][uint16(id)])))
			relocs = append(relocs, uint32(entry))
			entry += 16
			data.Write(res[t][uint16(id)])
		}
	}
	raw = append(raw, data.Bytes()...)
	for len(raw)%4 != 0 {
		raw = append(raw, 0)
	}
	var out bytes.Buffer
	const headerSize, sectionHeaderSize = 20, 40
	rawAt := headerSize + sectionHeaderSize
	relocAt := rawAt + len(raw)
	symbolsAt := relocAt + 10*len(relocs)
	_ = binary.Write(&out, le, struct {
		Machine, Sections          uint16
		Time, Symbols, SymbolCount uint32
		OptionalHeaderSize, Chars  uint16
	}{mr[0], 1, 0, uint32(symbolsAt), 1, 0, 0})
	_ = binary.Write(&out, le, struct {
		Name                                        [8]byte
		VirtualSize, VirtualAddress, RawSize, RawAt uint32
		RelocAt, LineNumbersAt                      uint32
		Relocs, LineNumbers                         uint16
		Characteristics                             uint32
	}{[8]byte{'.', 'r', 's', 'r', 'c'}, 0, 0, uint32(len(raw)), uint32(rawAt),
		uint32(relocAt), 0, uint16(len(relocs)), 0, 0x40000040})
	out.Write(raw)
	for _, r := range relocs {
		_ = binary.Write(&out, le, r)
		_ = binary.Write(&out, le, uint32(0))
		_ = binary.Write(&out, le, mr[1])
	}
	out.Write([]byte{'.', 'r', 's', 'r', 'c', 0, 0, 0})
	_ = binary.Write(&out, le, uint32(0))
	_ = binary.Write(&out, le, uint16(1))
	_ = binary.Write(&out, le, uint16(0))
	out.Write([]byte{3, 0})
	_ = binary.Write(&out, le, uint32(4))
	return out.Bytes(), nil
}

func main() {
	sysoArch := flag.String("syso", "", "emit a Windows .syso for this arch (amd64/arm64)")
	out := flag.String("o", "", "output path for -syso")
	flag.Parse()
	if *sysoArch != "" {
		data, err := syso(*sysoArch)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if *out == "" {
			fmt.Fprintln(os.Stderr, "-o is required with -syso")
			os.Exit(1)
		}
		if err := os.WriteFile(*out, data, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	files := map[string][]byte{
		"logo.svg":     []byte(svg()),
		"logo.png":     pngBytes(1024),
		"logo-256.png": pngBytes(256),
		"logo-128.png": pngBytes(128),
		"logo-64.png":  pngBytes(64),
		"logo-32.png":  pngBytes(32),
		"logo.ico":     ico(),
	}
	for name, data := range files {
		path := filepath.Join("assets", name)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("wrote", path, len(data))
	}
}
