# Makes dist\ShadowVault-Setup-<version>-<architecture>.exe and its SHA-256
# checksum. Run on Windows, from the top folder. Needs Inno Setup 6.
param([ValidateSet('amd64', 'arm64')][string]$Arch = 'amd64', [string]$Version = '0.9.3')
$ErrorActionPreference = 'Stop'
$iscc = "${env:ProgramFiles(x86)}\Inno Setup 6\ISCC.exe"
if (-not (Test-Path $iscc)) { throw 'Install Inno Setup 6 first: winget install JRSoftware.InnoSetup' }

& "$PSScriptRoot\build.ps1" -Arch $Arch
if ($LASTEXITCODE) { exit 1 }

$env:GOARCH = $Arch
try {
    & "$PSScriptRoot\licences.ps1" "dist\$Arch\THIRD-PARTY-LICENSES.txt" ./cmd/shadowvault ./cmd/shadowvaultd ./gui
} finally { Remove-Item Env:GOARCH }

& $iscc /Qp "/DArch=$Arch" "/DAppVersion=$Version" scripts\installer.iss
if ($LASTEXITCODE) { exit 1 }

$name = "ShadowVault-Setup-$Version-$Arch.exe"
"$((Get-FileHash "dist\$name").Hash.ToLower())  $name" | Set-Content -Encoding ASCII "dist\$name.sha256"
Get-Content "dist\$name.sha256"
