#!/usr/bin/env bash
# Cross-compile MailPrune single binaries for Windows/macOS/Linux.
# Usage: scripts/build.sh [version]   (default: internal/version value)
# Output: dist/mailprune-<version>-<os>-<arch>[.exe]
set -euo pipefail
cd "$(dirname "$0")/.."

VERSION="${1:-$(grep -oE 'Version = "[^"]+"' internal/version/version.go | cut -d'"' -f2)}"
COMMIT="$(git rev-parse --short HEAD 2>/dev/null || echo dev)"
LDFLAGS="-s -w -X github.com/learningdog1/mailprune/internal/version.Version=${VERSION} -X github.com/learningdog1/mailprune/internal/version.Commit=${COMMIT}"
mkdir -p dist
# Windows exe icon: generate .syso resources (pure Go, tools/genicon)
# into the main package for the windows builds, remove afterwards.
cleanup_syso() { rm -f cmd/mail-desktop/mailprune_windows_*.syso; }
trap cleanup_syso EXIT
for arch in amd64 arm64; do
  go run ./tools/genicon -syso "$arch" -o "cmd/mail-desktop/mailprune_windows_${arch}.syso"
done

for target in windows/amd64 windows/arm64 darwin/amd64 darwin/arm64 linux/amd64 linux/arm64; do
  os="${target%/*}"; arch="${target#*/}"
  out="dist/mailprune-${VERSION}-${os}-${arch}"
  ldflags="$LDFLAGS"
  if [ "$os" = "windows" ]; then out="${out}.exe"; ldflags="$LDFLAGS -H windowsgui"; fi
  echo "building ${out}"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "$ldflags" -o "$out" ./cmd/mail-desktop
done
echo "done: dist/"
ls -lh dist/
