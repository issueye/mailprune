package version

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"
)

// P23: one version, three places — mygo.json (mygo build / update
// manifest), this package's default (--version, build.sh fallback),
// and the release tag v<Version> (checked in release.yml). The
// first two must never drift.
func TestVersionMatchesMygoJSON(t *testing.T) {
	raw, err := os.ReadFile("../../mygo.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Version string `json:"version"`
		Updates *struct {
			PublicKey string `json:"publicKey"`
			GitHub    string `json:"github"`
		} `json:"updates"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Version != Version {
		t.Fatalf("mygo.json version %q != internal/version %q", cfg.Version, Version)
	}
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(Version) {
		t.Fatalf("version %q is not x.y.z (release tag v%s)", Version, Version)
	}
	// updates, once configured, must be complete: a public key
	// without the GitHub source (or vice versa) would build apps
	// that can never update. Absent entirely is the pre-key state.
	if cfg.Updates != nil && (cfg.Updates.PublicKey == "" || cfg.Updates.GitHub == "") {
		t.Fatalf("mygo.json updates incomplete: %+v", cfg.Updates)
	}
}
