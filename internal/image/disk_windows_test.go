package image

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

func TestRestoreToDisk(t *testing.T) {
	retryDelay = 10 * time.Millisecond

	original := gptDisk(512)
	l, open := imaged(t, original, 512)

	const size = testSize + 50<<20 // larger, so that the backup table has to move

	attach := func(size int64) (*VHDX, *Target) {
		t.Helper()

		known := map[int]bool{}

		before, _ := Disks()
		for _, d := range before {
			known[d.Number] = true
		}

		v, err := CreateVHDX(filepath.Join(t.TempDir(), "target.vhdx"), size, 512)
		if err != nil {
			t.Fatal(err)
		}

		after, _ := Disks()
		for _, d := range after {
			if !known[d.Number] && d.Size == size {
				target, err := OpenAny(d.Number)
				if err != nil {
					t.Fatal(err)
				}

				return v, target
			}
		}

		t.Fatal("the new disk is not listed")

		return nil, nil
	}

	v, d := attach(size)
	defer func() {
		if err := errors.Join(d.Close(), v.Close()); err != nil {
			t.Error(err)
		}
	}()

	fill := func() {
		t.Helper()

		old := bytes.Repeat([]byte("old data"), blockSize/8)
		for at := int64(0); at < size; at += blockSize {
			if _, err := v.WriteAt(old, at); err != nil {
				t.Fatal(err)
			}
		}
	}

	read := func(at, n int64) []byte {
		t.Helper()

		b := make([]byte, n)
		if _, err := handleIO(v.disk).ReadAt(b, at); err != nil {
			t.Fatal(err)
		}

		return b
	}

	nothing := func(bool, int64) {}

	// The connection breaks once in every segment, after a part of it.
	broken := map[[2]int]bool{}
	mu := make(chan struct{}, 1)

	flaky := func(ctx context.Context, p, s int) (io.ReadCloser, error) {
		mu <- struct{}{}
		defer func() { <-mu }()

		in, err := open(ctx, p, s)
		if err != nil || broken[[2]int{p, s}] {
			return in, err
		}

		broken[[2]int{p, s}] = true

		return io.NopCloser(io.MultiReader(io.LimitReader(in, 12345), errorReader{})), nil
	}

	fill()

	var written, checked atomic.Int64

	if err := d.Restore(t.Context(), l, flaky, func(checking bool, n int64) {
		if checking {
			checked.Add(n)
		} else {
			written.Add(n)
		}
	}); err != nil {
		t.Fatal(err)
	}

	if written.Load() != l.Saved() || checked.Load() < l.Saved() {
		t.Errorf("progress: %d written, %d checked, want %d", written.Load(), checked.Load(), l.Saved())
	}

	got := make([]byte, 0, size)
	for at := int64(0); at < size; at += blockSize {
		got = append(got, read(at, blockSize)...)
	}

	restored, err := parseLayout(bytes.NewReader(got), size, 512)
	if err != nil {
		t.Fatal(err)
	}

	for i, p := range l.Partitions {
		if q := restored.Partitions[i]; q.Offset != p.Offset || q.Size != p.Size || q.Type != p.Type {
			t.Errorf("partition %d: %+v, want %+v", i, q, p)
		}

		if !bytes.Equal(got[p.Offset:p.Offset+p.Size], original[p.Offset:p.Offset+p.Size]) {
			t.Errorf("partition %d has different contents", i)
		}
	}

	noTable := func(what string) {
		t.Helper()

		if !allZero(read(0, blockSize)) || !allZero(read(size-blockSize, blockSize)) {
			t.Errorf("%s: a partition table is still there", what)
		}
	}

	// Whatever goes wrong, the disk must not look complete.
	fill()

	ctx, cancel := context.WithCancel(t.Context())
	if err := d.Restore(ctx, l, open, func(bool, int64) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}

	noTable("cancelled")
	fill()

	if err := d.Restore(t.Context(), l, func(context.Context, int, int) (io.ReadCloser, error) { return nil, errors.New("server gone") }, nothing); err == nil || !strings.Contains(err.Error(), "server gone") {
		t.Errorf("no server: %v", err)
	}

	noTable("no server")
	fill()

	// The disk loses something after it was written.
	spoiled := false

	if err := d.Restore(t.Context(), l, open, func(checking bool, _ int64) {
		if checking && !spoiled {
			spoiled = true

			if _, err := v.WriteAt(bytes.Repeat([]byte("x"), 512), l.Partitions[1].Offset+100<<20); err != nil {
				t.Error(err)
			}
		}
	}); err == nil || !strings.Contains(err.Error(), "unreliable") {
		t.Errorf("a bad disk: %v", err)
	}

	noTable("bad disk")

	// Refused before anything is written.
	v2, small := attach(testSize / 2)
	old := bytes.Repeat([]byte("old data"), 64)

	if _, err := v2.WriteAt(old, 0); err != nil {
		t.Fatal(err)
	}

	if err := small.Restore(t.Context(), l, open, nothing); err == nil || !strings.Contains(err.Error(), "too small") {
		t.Errorf("a small disk: %v", err)
	}

	left := make([]byte, 512)
	if _, err := handleIO(v2.disk).ReadAt(left, 0); err != nil || !bytes.Equal(left, old) {
		t.Error("a small disk was changed")
	}

	if err := errors.Join(small.Close(), v2.Close()); err != nil {
		t.Error(err)
	}

	if err := l.Fits(size, 4096); err == nil {
		t.Error("a different sector size was accepted")
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("connection lost") }
