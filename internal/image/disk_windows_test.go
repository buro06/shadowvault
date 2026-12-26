package image

import (
	"bytes"
	"crypto/rand"
	"errors"
	"path/filepath"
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
