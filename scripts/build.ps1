# Cross-compile MailPrune single binaries (Windows PowerShell).
# Usage: .\scripts\build.ps1 [version]
param([string]$Version = "")
$ErrorActionPreference = "Stop"
Set-Location (Join-Path $PSScriptRoot "..")
if (-not $Version) {
  $Version = (Select-String -Path internal/version/version.go -Pattern 'Version = "([^"]+)"').Matches[0].Groups[1].Value
}
$Commit = (git rev-parse --short HEAD 2>$null); if (-not $Commit) { $Commit = "dev" }
$Ldflags = "-s -w -X github.com/learningdog1/mailprune/internal/version.Version=$Version -X github.com/learningdog1/mailprune/internal/version.Commit=$Commit"
New-Item -ItemType Directory -Force dist | Out-Null
# Windows exe icon: generate .syso resources (pure Go, tools/genicon).
foreach ($arch in @("amd64","arm64")) {
  go run ./tools/genicon -syso $arch -o "cmd/mail-desktop/mailprune_windows_$arch.syso"
  if ($LASTEXITCODE -ne 0) { throw "genicon failed: $arch" }
}
foreach ($target in @("windows/amd64","windows/arm64","darwin/amd64","darwin/arm64","linux/amd64","linux/arm64")) {
  $os, $arch = $target.Split("/")
  $out = "dist/mailprune-$Version-$os-$arch"
  $flags = $Ldflags
  if ($os -eq "windows") { $out += ".exe"; $flags = "$Ldflags -H windowsgui" }
  Write-Host "building $out"
  $env:CGO_ENABLED = "0"; $env:GOOS = $os; $env:GOARCH = $arch
  go build -trimpath -ldflags $flags -o $out ./cmd/mail-desktop
  if ($LASTEXITCODE -ne 0) { throw "build failed: $target" }
}
Write-Host "done: dist/"
Remove-Item -Force -ErrorAction SilentlyContinue cmd/mail-desktop/mailprune_windows_*.syso
