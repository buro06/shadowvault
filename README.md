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

They also install services named ShadowVaultTest and ShadowVaultControlTest, and attach small virtual
disks as drives Q, R and S for a while. One test
takes six minutes, waiting for Windows to clean up after a killed program; add
`-short` to skip it.

Each test uses its own `run-*` folder there and deletes it afterwards.

To build the programs into `dist\amd64` (or `-Arch arm64`), on Windows:

    powershell -ExecutionPolicy Bypass -File scripts\build.ps1

`gui\rsrc_windows_*.syso` hold the app's icon and manifest, which asks for
administrator rights. After changing `gui\icons\app.ico` or `gui\app.manifest`,
run this for `amd64` and `arm64`:

    wails3 generate syso -arch amd64 -icon gui\icons\app.ico -manifest gui\app.manifest -out gui\rsrc_windows_amd64.syso

The app has no JavaScript build step: `gui\assets` is embedded as it is.

## The app

Put the three programs in one folder under `Program Files` and start
`ShadowVault-GUI.exe`. It installs the service, connects to a server, and then
sets up backups, restores files, and changes retention. It holds no secrets and
does no work itself; the service does, whether or not the app is open.

- Closing the window leaves the tray icon; its menu has Quit. Windows 11 puts new
  tray icons behind the `^` arrow until they are dragged out.
- It shows a notification when a backup starts to fail, not at every retry.
- "Show it when I sign in" makes a scheduled task, because Windows does not start
  programs that need administrator rights in the usual way.
- WebView2 shows the window with a browser process that has no administrator
  rights, and the app obeys that process. Malware running as the same user could
  therefore control backups through an open app.

## Command line

Run these as administrator, so that every file can be read and its permissions
restored. `shadowvault <command> -h` lists the options.

    shadowvault init -host nas -user backup -key C:\keys\nas -path /backups/pc
    shadowvault backup C:\Users\me\Documents
    shadowvault snapshots
    shadowvault restore <snapshot> C:\restored [-path sub\file.txt]
    shadowvault retention -last 10 -daily 14
    shadowvault prune [-dry-run]
    shadowvault verify [-full]

### System images (experimental)

A virtual machine has started from a restored image, but no physical computer has
yet, so do not rely on images alone. See "Recovery" for restoring one to a disk.

    shadowvault backup -system-image
    shadowvault restore <snapshot> D:\restored\pc.vhdx
    shadowvault job system -system-image -at 03:00

An image holds the whole disk that Windows starts from: its partition table and
the EFI, Windows and recovery partitions. Double-clicking the restored `.vhdx`
in Windows opens it as a drive. On the computer it came from, Windows may keep it
offline, because two disks then have the same identity.

### Scheduled backups

These are run by a Windows service, installed and controlled as administrator:

    shadowvaultd install
    shadowvault password
    shadowvault job documents -path C:\Users\me\Documents -path D:\Photos -at 02:30
    shadowvault job work -path D:\Work -every 4
    shadowvault run documents
    shadowvault status

`shadowvaultd stop`, `start` and `uninstall` do what they say. Changing a job
means giving all of its options again. Put the programs in a folder that only
administrators can change, such as one under `Program Files`: the service runs
with full rights over the computer.

- A backup missed while the computer was off or asleep runs once, two minutes
  after it is back. Several missed times are made up for by one backup.
- A failed backup is tried again after 1, 2, 5, 15 and 30 minutes, then hourly,
  and at every scheduled time. Folders that were already saved are not repeated.
- Old snapshots are removed according to `retention` about once a day, after a
  backup.
- The computer does not go to sleep by itself during a backup.
- Stopping the service or shutting down interrupts a backup. It starts again two
  minutes after the service does, and does not upload the same data twice.
- A backup that makes no progress for an hour is stopped and tried again.
- The log is `C:\ProgramData\ShadowVault\logs\service.log`. Errors also go to the
  Windows event log (Application, source ShadowVault).

The service stores the repository password encrypted by Windows for the system
account, so other accounts cannot read it. Someone with administrator rights
over the computer can still get it.

## Recovery (experimental)

`shadowvault-recovery.exe` restores a system image straight to a disk, on a
computer that has no working Windows. It is one file without any settings.

Beforehand, save a recovery file in the app under Settings, or with
`shadowvault recovery-file E:\pc`. It holds the server's details and the SSH key,
encrypted with the repository password. Keep it away from the computer, and
remember the password: a recovery always needs it.

1. Make a Windows 11 installation USB stick with Microsoft's tool, and copy
   `shadowvault-recovery.exe` and the recovery file onto it.
2. Start the computer from it. At the first screen press Shift+F10 (on some
   laptops Shift+Fn+F10), and type `D:\shadowvault-recovery`. If it is not on D,
   try other letters.
3. Choose the recovery file, or type the server's details, use an SSH password or
   key file, and pick the repository's folder from a list. Then choose the image
   and the disk, and type `ERASE` and the disk's number. After a mistake the same
   question comes again, and `<` goes back to the previous one.

- **Everything on the chosen disk is lost.** Only blank disks are accepted, unless
  you answer `FORCE 1`, for example, for disk 1, or start the program with
  `-disk 1 -force`. It still shows what is on it and asks once. Numbers can differ from those in Windows.
- The disk must have room for the original's partitions, and the same sector size.
- All that was written is read back and compared. If anything goes wrong, or the
  power goes, the disk has no partition table rather than an incomplete Windows.
- It needs a wired network. Drivers for network and storage can be loaded.
- Windows may not start on very different hardware.
- The installation media restarts by itself after 72 hours.
- Servers that ask for a second step, such as a code, are not supported.
- Whoever has the recovery file and the repository password has the backups. If it
  is lost, remove its key from the server's `authorized_keys`.

### Repository password

The repository is encrypted with its password, which cannot be recovered or
reset. Settings are kept in `C:\ProgramData\ShadowVault`;
the password is there only if it was given to the service.

## Behaviour to know about

- Every image reads all used space on the disk again, but uploads only 1 MiB
  blocks that changed.
- Images keep Outlook's `.ost` files, which backups of files leave out. The
  contents of `pagefile.sys`, `swapfile.sys` and `hiberfil.sys` are not saved, nor
  are remains of deleted files on drives with a letter.
- While an image is made, hidden NTFS partitions such as the recovery one are
  locked. The EFI partition is read when nothing is writing to it.
- An image of a drive encrypted with BitLocker holds it decrypted, protected by
  the repository's encryption. A drive restored from it is not encrypted.
- Dynamic disks, Storage Spaces, drives spanning disks, and old-style (MBR) disks
  with extended partitions are refused.
- Images are all or nothing: if any part of the disk cannot be read, no snapshot
  is made. Without a shadow copy no image is made either.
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
- Windows itself leaves some files out of normal shadow copies, such as Outlook's `.ost`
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

A system image's root holds `image.json` (`image.Layout`) and `disk`, with a folder
per partition, counted from 0, and in it a file per 64 MiB segment that has data.

The root of any other snapshot holds `data` (the files), `metadata.json` (one
`ntfs.Record` per line) and `streams`. They must stay inside the snapshot: Kopia's
garbage collection deletes whatever it cannot reach from one.

Modification times stored by Kopia are only right to the second: the fraction is
a hash used to detect changes. The exact times are in `metadata.json`.
