SHADOWVAULT RECOVERY (EXPERIMENTAL)

Restores a system image, made by ShadowVault, to the disk of a computer that no
longer starts. EVERYTHING ON THAT DISK IS LOST.


YOU NEED

- A Windows 11 installation USB stick. Make one on any computer with Microsoft's
  tool: https://www.microsoft.com/software-download/windows11
- The repository password. Without it nobody can restore your backups.
- Your recovery file (its name ends in .shadowvault), saved earlier in the
  ShadowVault app under Settings. Without one, you need the server's address, the
  user name, the SSH password or key file, and the folder of the repository.
- A wired network connection.
- A disk with room for the original's partitions: normally at least as large as
  the original disk, however little of it was used.


STEPS

1. Copy shadowvault-recovery.exe and your recovery file to the top of the USB
   stick.
2. Start the broken computer from the USB stick.
3. At the first screen, press Shift+F10. On some laptops it is Shift+Fn+F10.
4. Type the following and press Enter. If it is not found, try E:, F: and so on
   in place of D:
       D:\shadowvault-recovery
5. Follow the questions. Enter accepts the answer in [brackets], and < goes back
   to the previous question. Nothing is written until you type ERASE and the
   number of the disk.
6. When it is done, remove the USB stick and restart.


IF THE DISK IS NOT BLANK

The program only accepts blank disks, to protect your data. To erase and use one
that holds something, look up its number in the list and answer FORCE and that
number, such as FORCE 0. You can also start the program that way:
       D:\shadowvault-recovery -disk 0 -force


GOOD TO KNOW

- If a restore is interrupted, start it again. The disk is left without
  partitions, so that an incomplete Windows cannot be mistaken for a good one.
- If no network or no disk is found, a driver can be loaded: put its .inf file
  and the files next to it on the USB stick, and type D when asked.
- If the disk was encrypted with BitLocker, the restored one is not. Turn it on
  again in Windows.
- Windows may not start on very different hardware.
- Do not use the old and the restored computer on one network at the same time.
  They have the same name and identity.

This program contains no part of Windows. Windows is a trademark of Microsoft,
which does not make or endorse this program.
