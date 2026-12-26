// Package version holds the build identity injected at link time.
//
// Version's default must match mygo.json's version (guarded by
// version_test.go): the release tag is v<Version>, mygo build reads
// mygo.json for the update manifest, and scripts/build.sh /
// MYGO_LDFLAGS inject this variable for --version output.
package version

// Version is the application version, overridden in release builds through
//
//	-ldflags "-X github.com/learningdog1/mailprune/internal/version.Version=x.y.z"
var Version = "0.2.0"

// Commit is the source revision, "dev" outside release builds.
var Commit = "dev"

// String returns the version, suffixed with the commit when it is known.
func String() string {
	if Commit == "" || Commit == "dev" {
		return Version
	}
	return Version + "+" + Commit
}
