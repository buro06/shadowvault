# shadowvault

A Windows backup tool: incremental, deduplicated and encrypted backups to an
SFTP server. Early development; do not rely on it for real backups yet.

Storage is handled by [Kopia](https://github.com/kopia/kopia), pinned at
v0.23.1 and used only through `internal/repo`.

## Development

Source is edited on a Mac; everything is built and tested on a Windows VM.

    export SHADOWVAULT_VM=user@host
    scripts/vm.sh sync
    scripts/vm.sh run 'go vet ./...; go test ./...'

Login uses `~/.ssh/shadowvault_ed25519` (override with `SHADOWVAULT_VM_KEY`).

Integration tests are skipped unless these are set on the VM:

| Variable | Value |
|---|---|
| `SHADOWVAULT_TEST_HOST` | SFTP server name (port 22) |
| `SHADOWVAULT_TEST_USER` | SFTP user |
| `SHADOWVAULT_TEST_KEY` | Absolute path to the private key |
| `SHADOWVAULT_TEST_HOSTKEYS` | All of the server's host keys, `;`-separated |
| `SHADOWVAULT_TEST_DIR` | Absolute, existing folder on the server for test repositories |

They also attach small virtual disks as drives Q, R and S for a while. One test
takes six minutes, waiting for Windows to clean up after a killed program; add
`-short` to skip it.

Each test uses its own `run-*` folder there and deletes it afterwards.

## Use

Run these as administrator, so that every file can be read and its permissions
restored. `shadowvault <command> -h` lists the options.

    shadowvault init -host nas -user backup -key C:\keys\nas -path /backups/pc
    shadowvault backup C:\Users\me\Documents
    shadowvault snapshots
    shadowvault restore <snapshot> C:\restored [-path sub\file.txt]
    shadowvault retention -last 10 -daily 14
    shadowvault prune [-dry-run]
    shadowvault verify [-full]

The repository is encrypted with its password, which cannot be recovered or
reset. Settings are kept in `C:\ProgramData\ShadowVault`; the password is not.

## Behaviour to know about

- Restores bring back contents, names, times, owner, permissions, alternate data
  streams, the read-only, hidden and system attributes, junctions and symbolic
  links. Audit rules (SACLs), EFS encryption, NTFS compression and hard links
  are not kept: a hard-linked file is restored as separate copies.
- Files that cannot be read are skipped, listed, and make `backup` exit with 3.
- Files are read from a shadow copy, so open and locked files are included as
  they were at one moment, after programs that support it wrote out their data.
  Drives that cannot have shadow copies (FAT32, exFAT, network) are read
  directly, with a note. If a drive should give one but does not, the backup
  still runs, reports it, and exits with 3.
- Shadow copies use free space on the drive while a backup runs. If Windows runs
  out and drops the copy, the backup fails instead of saving part of the files;
  the next one continues from what was uploaded.
- If a backup is killed, Windows removes its shadow copy after about six minutes.
- When a whole drive is backed up, `pagefile.sys`, `swapfile.sys`,
  `hiberfil.sys` and `System Volume Information` in its root are left out.
- Files that OneDrive keeps only online are skipped and listed, not downloaded.
- Windows itself leaves some files out of shadow copies, such as Outlook's `.ost`
  caches. The registry key `FilesNotToSnapshot` lists them.
- A file is read again only if its size, times or change journal entry differ
  from the previous backup. On drives without a change journal, files that a
  program has open are always read again.
- A restore only writes to an empty or new folder.
- `backup` never deletes anything. Only `prune` applies retention, and only to
  snapshots of the computer it runs on.
- `prune` frees space gradually: data must be unused for about a day, and it
  takes at least two runs some hours apart. Roughly one 20 MB storage file's
  worth of deleted data can stay behind.
- `verify` checks that all data is present; `verify -full` also downloads it to
  detect damage.

## Repository format

Each snapshot's root holds `data` (the files), `metadata.json` (one
`ntfs.Record` per line) and `streams`. They must stay inside the snapshot: Kopia's
garbage collection deletes whatever it cannot reach from one.

Modification times stored by Kopia are only right to the second: the fraction is
a hash used to detect changes. The exact times are in `metadata.json`.
