package assets

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"os"
	"strings"
	"testing"
)

func TestLogoAssets(t *testing.T) {
	for name, data := range map[string][]byte{
		"logo.png": LogoPNG, "logo-256.png": Logo256PNG,
		"logo-128.png": Logo128PNG, "logo-64.png": Logo64PNG,
		"logo-32.png": Logo32PNG,
	} {
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cfg.Width != cfg.Height || cfg.Width == 0 {
			t.Errorf("%s: not square: %dx%d", name, cfg.Width, cfg.Height)
		}
	}
	svg := string(LogoSVG)
	for _, want := range []string{"#c0562f", "#7fa383", "#faf3e3", "viewBox"} {
		if !strings.Contains(svg, want) {
			t.Errorf("logo.svg missing %s", want)
		}
	}
	ico, err := os.ReadFile("logo.ico")
	if err != nil {
		t.Fatal(err)
	}
	if len(ico) < 6 || binary.LittleEndian.Uint16(ico[2:]) != 1 ||
		binary.LittleEndian.Uint16(ico[4:]) != 7 {
		t.Errorf("logo.ico header wrong: %v", ico[:6])
	}
}
