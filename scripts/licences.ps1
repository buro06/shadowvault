# Collects the licences of everything in the given programs, which must go with
# them. GOARCH is taken from the environment.
param([Parameter(Mandatory)][string]$Out, [Parameter(Mandatory, ValueFromRemainingArguments)][string[]]$Packages)
$ErrorActionPreference = 'Stop'
$modules = @(go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}|{{.Version}}|{{.Dir}}{{end}}{{end}}' @Packages | Where-Object { $_ } | Sort-Object -Unique)
if ($LASTEXITCODE) { throw 'go list failed' }

$line = '=' * 78
$text = @('ShadowVault contains the following software.')
foreach ($m in @("The Go programming language|$(go env GOVERSION)|$(go env GOROOT)") + $modules) {
    $path, $version, $folder = $m -split '\|'
    $files = @(Get-ChildItem $folder -File | Where-Object { $_.Name -match '^(LICEN[SC]E|COPYING|NOTICE|PATENTS)' })
    if (-not ($files | Where-Object { $_.Name -match '^(LICEN|COPYING)' })) { throw "no licence found for $path" }
    foreach ($f in $files) { $text += '', $line, "$path $version - $($f.Name)", $line, '', (Get-Content -Raw -Encoding UTF8 $f.FullName) }
}
$text -join "`r`n" | Set-Content -Encoding UTF8 $Out
"$($modules.Count) modules"
