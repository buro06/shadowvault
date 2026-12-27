# Makes dist\shadowvault-recovery-<architecture>.zip, for people to download, and
# its SHA-256 checksum. Run on Windows, from the top folder.
param([ValidateSet('amd64', 'arm64')][string]$Arch = 'amd64')
$ErrorActionPreference = 'Stop'
$name = "shadowvault-recovery-$Arch"
$dir = "dist\$name"
if (Test-Path $dir) { Remove-Item -Recurse $dir }
New-Item -ItemType Directory $dir | Out-Null

# The licences of everything in the program must go with it.
$modules = @{}
$env:GOARCH = $Arch
$env:CGO_ENABLED = '0'
try {
    go build -trimpath -ldflags '-s -w' -o "$dir\shadowvault-recovery.exe" ./cmd/shadowvault-recovery
    if ($LASTEXITCODE) { exit 1 }
    go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}|{{.Version}}|{{.Dir}}{{end}}{{end}}' ./cmd/shadowvault-recovery |
        Where-Object { $_ } | ForEach-Object { $modules[$_] = 1 }
    if ($LASTEXITCODE) { exit 1 }
} finally { Remove-Item Env:GOARCH, Env:CGO_ENABLED }

$line = '=' * 78
$text = @("shadowvault-recovery contains the following software.")
foreach ($m in @("The Go programming language|$(go env GOVERSION)|$(go env GOROOT)") + ($modules.Keys | Sort-Object)) {
    $path, $version, $folder = $m -split '\|'
    $files = @(Get-ChildItem $folder -File | Where-Object { $_.Name -match '^(LICEN[SC]E|COPYING|NOTICE|PATENTS)' })
    if (-not ($files | Where-Object { $_.Name -match '^(LICEN|COPYING)' })) { throw "no licence found for $path" }
    foreach ($f in $files) { $text += '', $line, "$path $version - $($f.Name)", $line, '', (Get-Content -Raw -Encoding UTF8 $f.FullName) }
}
$text -join "`r`n" | Set-Content -Encoding UTF8 "$dir\THIRD-PARTY-LICENSES.txt"
(Get-Content -Raw scripts\recovery-readme.txt) -replace "`r?`n", "`r`n" | Set-Content -NoNewline -Encoding ASCII "$dir\README.txt"

Compress-Archive -Force "$dir\*" "dist\$name.zip"
"$((Get-FileHash "dist\$name.zip").Hash.ToLower())  $name.zip" | Set-Content -Encoding ASCII "dist\$name.zip.sha256"
Remove-Item -Recurse $dir
Get-Content "dist\$name.zip.sha256"
"$($modules.Count) modules"
