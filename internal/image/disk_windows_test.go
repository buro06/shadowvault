package image

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDisks(t *testing.T) {
	system, err := SystemDisk()
	if err != nil {
		t.Fatal(err)
	}

	if d, err := OpenBlank(system); !errors.Is(err, ErrNotBlank) {
		t.Fatalf("the system disk was opened as blank: %v, %v", d, err)
	}

	before, err := Disks()
	if err != nil {
		t.Log(err)
	}

	known := map[int]bool{}

	for _, d := range before {
		t.Logf("%+v", d)
		known[d.Number] = true
	}

	if !known[system] {
		t.Fatal("the system disk is not listed")
	}

	const size = 256 << 20

	v, err := CreateVHDX(filepath.Join(t.TempDir(), "blank.vhdx"), size, 512)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close() //nolint:errcheck

	after, err := Disks()
	if err != nil {
		t.Log(err)
	}

	n := -1

	for _, d := range after {
		if !known[d.Number] && d.Size == size {
			n = d.Number
			t.Logf("%+v", d)
		}
	}

	if n < 0 {
		t.Fatal("the new disk is not listed")
	}

	// As Windows does with a new disk.
	sector := make([]byte, 512)
	copy(sector[440:], "\x9f\x0e\x9f\x0e")

	if _, err := v.WriteAt(sector, 0); err != nil {
		t.Fatal(err)
	}

	d, err := OpenBlank(n)
	if err != nil {
		t.Fatal(err)
	}

	want, got := make([]byte, blockSize), make([]byte, blockSize)
	rand.Read(want) //nolint:errcheck

	if _, err := d.WriteAt(want, size-blockSize); err != nil {
		t.Fatal(err)
	}

	if err := errors.Join(d.Flush(), d.Close()); err != nil {
		t.Fatal(err)
	}

	if _, err := handleIO(v.disk).ReadAt(got, size-blockSize); err != nil || !bytes.Equal(got, want) {
		t.Fatal("the disk does not hold what was written", err)
	}

	if _, err := OpenBlank(n); !errors.Is(err, ErrNotBlank) {
		t.Fatal("a disk with data was opened as blank:", err)
	}
}

func TestOpenAny(t *testing.T) {
	system, err := SystemDisk()
	if err != nil {
		t.Fatal(err)
	}

	if d, err := OpenAny(system); !errors.Is(err, ErrInUse) {
		t.Fatalf("the system disk was opened: %v, %v", d, err)
	}

	dir := t.TempDir()
	file := filepath.Join(dir, "used.vhdx")

	diskpart := func(commands ...string) {
		t.Helper()

		script := filepath.Join(dir, "script.txt")
		if err := os.WriteFile(script, []byte(strings.Join(commands, "\r\n")), 0o600); err != nil {
			t.Fatal(err)
		}

		if out, err := exec.Command("diskpart", "/s", script).CombinedOutput(); err != nil {
			t.Fatalf("diskpart: %v\n%s", err, out)
		}
	}

	const size = 300 << 20

	diskpart(`create vdisk file="`+file+`" maximum=300 type=expandable`, "attach vdisk")
	t.Cleanup(func() { diskpart(`select vdisk file="`+file+`"`, "detach vdisk") })
	diskpart(`select vdisk file="`+file+`"`, "convert gpt", "create partition primary", "format fs=ntfs quick label=Precious", "assign")

	find := func() Disk {
		t.Helper()

		all, err := Disks()
		if err != nil {
			t.Log(err)
		}

		for _, d := range all {
			if d.Size == size && d.Bus == "virtual disk file" {
				return d
			}
		}

		t.Fatal("the new disk is not listed")

		return Disk{}
	}

	n := find().Number

	contents, err := Contents(n)
	if err != nil || !strings.Contains(strings.Join(contents, "; "), `NTFS "Precious"`) {
		t.Fatalf("contents: %q, %v", contents, err)
	}

	if _, err := OpenBlank(n); !errors.Is(err, ErrNotBlank) {
		t.Fatal("a disk in use was opened as blank:", err)
	}

	d, err := OpenAny(n)
	if err != nil {
		t.Fatal(err)
	}

	if !find().Offline {
		t.Error("the disk is still online while being written")
	}

	// Everything, so also what a mounted drive would not let through.
	want, got := make([]byte, blockSize), make([]byte, blockSize)
	for i := range want {
		want[i] = byte(i % 251)
	}

	for at := int64(0); at < size; at += blockSize {
		if _, err := d.WriteAt(want, at); err != nil {
			t.Fatal(err)
		}
	}

	for at := int64(0); at < size; at += blockSize {
		if _, err := d.ReadAt(got, at); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("different data at %d: %v", at, err)
		}
	}

	if err := errors.Join(d.Flush(), d.Close()); err != nil {
		t.Fatal(err)
	}

	if d := find(); d.Offline || d.Partitions != 0 {
		t.Errorf("after closing: %+v", d)
	}
}
