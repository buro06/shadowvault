# Builds the programs into dist\<architecture>. Run on Windows, from the
# top folder. The icon and manifest come from gui\*.syso; see README.md.
param([ValidateSet('amd64', 'arm64')][string]$Arch = 'amd64')
$ErrorActionPreference = 'Stop'
$out = "dist\$Arch"
New-Item -ItemType Directory -Force $out | Out-Null
$env:GOARCH = $Arch
$env:CGO_ENABLED = '0'
try {
    go build -trimpath -ldflags '-s -w' -o "$out\shadowvault.exe" ./cmd/shadowvault
    if ($LASTEXITCODE) { exit 1 }
    go build -trimpath -ldflags '-s -w' -o "$out\shadowvaultd.exe" ./cmd/shadowvaultd
    if ($LASTEXITCODE) { exit 1 }
    go build -trimpath -ldflags '-s -w' -o "$out\shadowvault-recovery.exe" ./cmd/shadowvault-recovery
    if ($LASTEXITCODE) { exit 1 }
    go build -trimpath -tags production -ldflags '-s -w -H windowsgui' -o "$out\ShadowVault-GUI.exe" ./gui
    if ($LASTEXITCODE) { exit 1 }
} finally { Remove-Item Env:GOARCH, Env:CGO_ENABLED }
