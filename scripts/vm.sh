#!/bin/bash
# Sync the source to the Windows development VM and optionally run PowerShell there.
#   scripts/vm.sh sync              copy the source to the VM
#   scripts/vm.sh run '<command>'   run a command in the source folder
#   scripts/vm.sh pull <file>...    copy generated files (go.mod, go.sum) back
# SHADOWVAULT_VM is user@host. Login uses a dedicated key; no passwords here.
set -euo pipefail
cd "$(dirname "$0")/.."
: "${SHADOWVAULT_VM:?set SHADOWVAULT_VM to user@host}"
root='C:\shadowvault-dev'
vm=(ssh -i "${SHADOWVAULT_VM_KEY:-$HOME/.ssh/shadowvault_ed25519}" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=10 "$SHADOWVAULT_VM")

ps() { # run PowerShell text on the VM, returning the last native exit code
  local text="\$ProgressPreference='SilentlyContinue'
\$env:Path=[Environment]::GetEnvironmentVariable('Path','Machine')+';'+[Environment]::GetEnvironmentVariable('Path','User')
$1
exit \$LASTEXITCODE"
  "${vm[@]}" "powershell -NoProfile -OutputFormat Text -EncodedCommand $(printf %s "$text" | iconv -f UTF-8 -t UTF-16LE | base64 | tr -d '\n')" </dev/null
}

cmd=${1:?sync, run or pull}; shift
case $cmd in
sync)
  # Empty the VM's copy first so files deleted here do not linger there.
  ps "\$ErrorActionPreference='Stop'; if(Test-Path '$root\\src'){ Get-ChildItem -Force '$root\\src' | Remove-Item -Recurse -Force }; New-Item -ItemType Directory -Force '$root\\src' | Out-Null; \$global:LASTEXITCODE=0"
  COPYFILE_DISABLE=1 tar --exclude .git --exclude .idea --exclude plan.md -cf - . | "${vm[@]}" "tar -xf - -C $root\\src" ;;
run) ps "Set-Location '$root\\src'; $*" ;;
pull) for f in "$@"; do "${vm[@]}" "type $root\\src\\${f//\//\\}" </dev/null | tr -d '\r' >"$f.tmp" && mv "$f.tmp" "$f"; done ;;
*) echo "unknown command: $cmd" >&2; exit 2 ;;
esac
