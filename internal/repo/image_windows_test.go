package repo

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func diskpart(t *testing.T, commands ...string) {
	t.Helper()

	script := filepath.Join(t.TempDir(), "script.txt")
	write(t, script, []byte(strings.Join(commands, "\r\n")))

	if out, err := exec.Command("diskpart", "/s", script).CombinedOutput(); err != nil {
		t.Fatalf("diskpart: %v\n%s", err, out)
	}
}

func powershell(t *testing.T, command string) string {
	t.Helper()

	out, err := exec.Command("powershell", "-NoProfile", "-Command", command).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", command, err, out)
	}

	return strings.TrimSpace(string(out))
}

func waitFor(t *testing.T, path string) bool {
	t.Helper()

	for range 50 {
		if _, err := os.Stat(path); err == nil {
			return true
		}

		time.Sleep(100 * time.Millisecond)
	}

	return false
}

// ends returns the start and end of a disk, where its partition tables are.
func ends(t *testing.T, disk string, size int64) (head, tail []byte) {
	t.Helper()

	f, err := os.Open(`\\.\PhysicalDrive` + disk)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	head, tail = make([]byte, 1<<20), make([]byte, 33*512)

	_, err1 := f.ReadAt(head, 0)
	_, err2 := f.ReadAt(tail, size-int64(len(tail)))

	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}

	return head, tail
}

func requireSameBytes(t *testing.T, what string, want, got []byte) {
	t.Helper()

	for i := range want {
		if want[i] != got[i] {
			end := min(len(want), i+32)
			t.Errorf("%s differs from byte %d on: %x, want %x", what, i, got[i:end], want[i:end])

			return
		}
	}
}

// TestImage saves a disk laid out like a real system disk, restores it to a new
// virtual disk, and compares the two.
func TestImage(t *testing.T) {
	const size = 2 << 30

	dir := t.TempDir()
	original, restored := filepath.Join(dir, "original.vhdx"), filepath.Join(dir, "restored.vhdx")

	if _, err := os.Stat(`U:\`); err == nil {
		t.Fatal("drive U is already in use")
	}

	detach := func(file string) {
		exec.Command("powershell", "-NoProfile", "-Command", "Dismount-DiskImage '"+file+"'").Run() //nolint:errcheck
	}

	t.Cleanup(func() { detach(original); detach(restored) })

	diskpart(t, `create vdisk file="`+original+`" maximum=2048 type=expandable`, `select vdisk file="`+original+`"`, "attach vdisk", "convert gpt")
	diskpart(t, `select vdisk file="`+original+`"`,
		"create partition efi size=100", "format fs=fat32 quick label=EFI",
		"create partition primary size=1200", "format fs=ntfs quick label=Windows", "assign letter=U",
		"create partition primary", "format fs=ntfs quick label=Recovery",
		"set id=de94bba4-06d1-4d40-a16a-bfd50179d6ac")

	number := powershell(t, "(Get-DiskImage '"+original+"').Number")

	disk, err := strconv.Atoi(number)
	if err != nil {
		t.Fatal(err)
	}

	// An EFI partition's drive letter would stay behind when its disk goes.
	efi := func() string {
		return powershell(t, "(Get-Partition -DiskNumber "+number+" | ? Type -eq System).AccessPaths[0]") + `EFI\Boot\bootx64.efi`
	}
	loader := random(300_000)
	write(t, efi(), loader)

	// Fragments, small files inside the file table, streams, and free space that
	// still holds deleted data.
	secret := bytes.Repeat([]byte("deleted data"), 4<<20/12)

	for i := range 200 {
		write(t, filepath.Join(`U:\files`, strconv.Itoa(i)+".bin"), random(1+i*1000))
	}

	write(t, `U:\files\big.bin`, random(150<<20))
	write(t, `U:\pagefile.sys`, secret)
	write(t, `U:\files\deleted.bin`, secret)
	write(t, `U:\files\notes.txt:stream`, []byte("in a stream"))

	for i := 0; i < 200; i += 2 {
		if err := os.Remove(filepath.Join(`U:\files`, strconv.Itoa(i)+".bin")); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Remove(`U:\files\deleted.bin`); err != nil {
		t.Fatal(err)
	}

	local := testLocal(t)
	dst := testServer(t)

	if err := Create(t.Context(), dst, local, testPassword); err != nil {
		t.Fatal(err)
	}

	r := openRepo(t, local)

	first, err := r.backupImage(t.Context(), disk, "test disk", nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("first image: %d MB used, %d MB uploaded, notes %q", first.Bytes>>20, first.Uploaded>>20, first.Notes)

	if len(first.Notes) != 0 || !first.Image || first.Bytes < 150<<20 || first.Bytes > 1200<<20 {
		t.Errorf("first image: %+v", first)
	}

	// Change a little.
	write(t, `U:\files\1.bin`, []byte("changed"))
	var second Snapshot

	// A subtest, so that the file is released afterwards.
	t.Run("open file", func(t *testing.T) {
		lockFile(t, `U:\files\open.bin`)

		if second, err = r.backupImage(t.Context(), disk, "test disk", nil); err != nil {
			t.Fatal(err)
		}
	})

	if t.Failed() {
		t.FailNow()
	}

	t.Logf("second image: %d KB uploaded", second.Uploaded>>10)

	if second.Uploaded > 12<<20 {
		t.Errorf("a small change uploaded %d bytes", second.Uploaded)
	}

	if out := powershell(t, "@(Get-CimInstance Win32_ShadowCopy | ? VolumeName -eq (Get-Volume U).Path).Count"); out != "0" {
		t.Errorf("%s shadow copies were left behind", out)
	}

	want := tree(t, `U:\files`)
	head, tail := ends(t, number, size)

	// Single files, without restoring the whole disk.
	if items, err := r.List(t.Context(), second.ID, ""); err != nil || len(items) != 2 || items[0].Name != "U:" || items[1].Name != "Partition 4" {
		t.Errorf("drives in the image: %+v, %v", items, err)
	}

	if items, err := r.List(t.Context(), second.ID, `u:\FILES`); err != nil || len(items) != len(want)-1 {
		t.Errorf("%d items in a folder, %v; want %d", len(items), err, len(want)-1)
	}

	part := filepath.Join(dir, "part")
	if problems, err := r.Restore(t.Context(), second.ID, `u:\files`, part, nil); err != nil || len(problems) > 0 {
		t.Errorf("restore a folder: %v, %v", problems, err)
	} else {
		requireSameTree(t, want, tree(t, part))
		requireContents(t, filepath.Join(part, "notes.txt:stream"), "in a stream")
	}

	if _, err := r.Restore(t.Context(), second.ID, "", dir, nil); err == nil || !strings.Contains(err.Error(), ".vhdx") {
		t.Errorf("restore to a folder: %v", err)
	}

	if _, err := r.Restore(t.Context(), second.ID, "", original, nil); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("restore over a file: %v", err)
	}

	// A cancelled restore leaves nothing.
	ctx, cancel := context.WithCancel(t.Context())
	if _, err := r.Restore(ctx, second.ID, "", restored, func(RestoreProgress) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled restore: %v", err)
	}

	if _, err := os.Stat(restored); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a cancelled restore left its file: %v", err)
	}

	// Two disks with the same identity cannot be attached at once.
	detach(original)

	var last RestoreProgress
	if problems, err := openRepo(t, local).Restore(t.Context(), second.ID, "", restored, func(p RestoreProgress) {
		if p.Bytes > last.Bytes {
			last = p
		}
	}); err != nil || len(problems) > 0 {
		t.Fatal(err, problems)
	}

	if last.TotalBytes == 0 {
		t.Error("no progress was reported")
	}

	powershell(t, "Mount-DiskImage '"+restored+"' | Out-Null")

	number = powershell(t, "(Get-DiskImage '"+restored+"').Number")
	h, l := ends(t, number, size)
	requireSameBytes(t, "start of the disk", head, h)
	requireSameBytes(t, "end of the disk", tail, l)

	if !waitFor(t, `U:\files`) {
		powershell(t, "Get-Partition -DiskNumber "+number+" | ? Size -eq 1200MB | Set-Partition -NewDriveLetter U")
	}

	if !waitFor(t, `U:\files`) {
		t.Fatal("the restored drive cannot be opened")
	}

	requireSameTree(t, want, tree(t, `U:\files`))
	requireContents(t, `U:\files\1.bin`, "changed")
	requireContents(t, `U:\files\open.bin`, "locked")
	requireContents(t, `U:\files\notes.txt:stream`, "in a stream")

	if data, err := os.ReadFile(`U:\pagefile.sys`); err != nil || len(data) != len(secret) || bytes.Contains(data, []byte("deleted")) {
		t.Errorf("pagefile.sys: %d bytes, %v; want it empty of data", len(data), err)
	}

	if out, err := exec.Command("chkdsk", "U:").CombinedOutput(); err != nil {
		t.Errorf("chkdsk: %v\n%s", err, out)
	}

	// The other partitions, by their labels.
	labels := powershell(t, "(Get-Partition -DiskNumber "+number+" | Get-Volume | Sort-Object FileSystemLabel | % { $_.FileSystemLabel + '=' + $_.FileSystem + '=' + $_.HealthStatus }) -join ','")
	if labels != "EFI=FAT32=Healthy,Recovery=NTFS=Healthy,Windows=NTFS=Healthy" {
		t.Errorf("volumes: %s", labels)
	}

	if data, err := os.ReadFile(efi()); err != nil || !bytes.Equal(data, loader) {
		t.Errorf("the EFI partition's file: %d bytes, %v", len(data), err)
	}
}
