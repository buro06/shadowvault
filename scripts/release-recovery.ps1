# Makes dist\shadowvault-recovery-<architecture>.zip, for people to download, and
# its SHA-256 checksum. Run on Windows, from the top folder.
param([ValidateSet('amd64', 'arm64')][string]$Arch = 'amd64')
$ErrorActionPreference = 'Stop'
$name = "shadowvault-recovery-$Arch"
$dir = "dist\$name"
if (Test-Path $dir) { Remove-Item -Recurse $dir }
New-Item -ItemType Directory $dir | Out-Null

$env:GOARCH = $Arch
$env:CGO_ENABLED = '0'
try {
    go build -trimpath -ldflags '-s -w' -o "$dir\shadowvault-recovery.exe" ./cmd/shadowvault-recovery
    if ($LASTEXITCODE) { exit 1 }
    & "$PSScriptRoot\licences.ps1" "$dir\THIRD-PARTY-LICENSES.txt" ./cmd/shadowvault-recovery
} finally { Remove-Item Env:GOARCH, Env:CGO_ENABLED }

(Get-Content -Raw scripts\recovery-readme.txt) -replace "`r?`n", "`r`n" | Set-Content -NoNewline -Encoding ASCII "$dir\README.txt"

Copy-Item LICENSE "$dir\LICENSE.txt"

Compress-Archive -Force "$dir\*" "dist\$name.zip"
"$((Get-FileHash "dist\$name.zip").Hash.ToLower())  $name.zip" | Set-Content -Encoding ASCII "dist\$name.zip.sha256"
Remove-Item -Recurse $dir
Get-Content "dist\$name.zip.sha256"
