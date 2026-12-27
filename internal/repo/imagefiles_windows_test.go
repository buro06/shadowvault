package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/windows"

	"shadowvault/internal/image"
)

type noClose struct{ io.ReadSeeker }

func (noClose) Close() error { return nil }

// TestImageFiles takes files of every kind that Windows makes out of an image,
// and compares them with what Windows itself says about them.
func TestImageFiles(t *testing.T) {
	root := newDrive(t, "V", "ntfs")
	src := root + "source"
	in := func(name string) string { return filepath.Join(src, name) }

	write(t, in("empty.txt"), nil)
	write(t, in("small.txt"), []byte("in the file table"))
	write(t, in("large.bin"), random(20<<20+123))
	write(t, in("Ünï 文件 😀.txt"), []byte("name"))
	write(t, in(strings.Repeat("long", 60)+".txt"), []byte("long name"))
	write(t, in("streams.txt"), []byte("main"))
	write(t, in("streams.txt:small"), []byte("stream"))
	write(t, in("streams.txt:large"), random(3<<20))
	write(t, in(`folder\inside.txt`), []byte("inside"))
	write(t, in("folder:note"), []byte("stream on a folder"))
	write(t, in("denied.txt"), []byte("nobody may read this"))
	write(t, in("other-owner.txt"), []byte("owned by SYSTEM"))
	write(t, in("hidden.txt"), []byte("hidden"))
	write(t, in(`target\file.txt`), []byte("target"))
	write(t, root+"pagefile.sys", []byte(strings.Repeat("memory", 10000)))

	for i := range 3000 { // an index with several levels
		write(t, in(fmt.Sprintf(`many\file with a rather long name, number %d.txt`, i)), []byte(strconv.Itoa(i)))
	}

	if err := errors.Join(os.Symlink("target", in("dir-symlink")), os.Symlink("small.txt", in("file-symlink")), os.Link(in("large.bin"), in("hard-link.bin"))); err != nil {
		t.Fatal(err)
	}

	command(t, "cmd", "/c", "mklink", "/J", in("junction"), in("target"))
	command(t, "icacls", in("folder"), "/inheritance:d", "/grant", "*S-1-5-32-546:(OI)(CI)R")
	command(t, "icacls", in("other-owner.txt"), "/setowner", "*S-1-5-18")
	command(t, "icacls", in("denied.txt"), "/inheritance:r", "/grant:r", "*S-1-5-18:F")
	setAttributes(t, in("hidden.txt"), windows.FILE_ATTRIBUTE_HIDDEN|windows.FILE_ATTRIBUTE_SYSTEM|windows.FILE_ATTRIBUTE_READONLY)

	// So many pieces that one record cannot list them, with holes in between.
	write(t, in("pieces.bin"), nil)
	command(t, "fsutil", "sparse", "setflag", in("pieces.bin"))

	f, err := os.OpenFile(in("pieces.bin"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	for i := range int64(1500) {
		if _, err := f.WriteAt(random(4096), i*128<<10+i%16*4096); err != nil {
			t.Fatal(err)
		}
	}

	// Allocated, but never written after the start.
	if err := errors.Join(f.Close(), os.WriteFile(in("tail.bin"), []byte("start"), 0o644), os.Truncate(in("tail.bin"), 3<<20)); err != nil {
		t.Fatal(err)
	}

	// Some of it compresses well, some not at all, and some is zeros.
	mixed := slices.Concat(bytes.Repeat([]byte("compress me, please. "), 20000), random(200_000), make([]byte, 300_000), []byte("the end"))

	for _, how := range []string{"lznt1", "xpress4k", "xpress8k", "xpress16k", "lzx"} {
		name := in("compressed " + how + ".bin")
		write(t, name, mixed)

		if how == "lznt1" {
			command(t, "compact", "/c", name)
		} else {
			command(t, "compact", "/c", "/exe:"+how, name)
		}
	}

	exe, err := os.ReadFile(filepath.Join(os.Getenv("SystemRoot"), `System32\notepad.exe`))
	if err != nil {
		t.Fatal(err)
	}

	write(t, in("program.exe"), exe)
	command(t, "compact", "/c", "/exe:lzx", in("program.exe"))

	cloud := in("cloud")
	write(t, filepath.Join(cloud, "sub", "full.txt"), []byte("on this computer"))
	write(t, filepath.Join(cloud, "sub", "online.txt"), make([]byte, 100_000))
	makeCloudFolder(t, cloud, filepath.Join(cloud, "sub", "full.txt"), filepath.Join(cloud, "sub", "online.txt"))

	disk, err := strconv.Atoi(powershell(t, "(Get-Partition -DriveLetter V).DiskNumber"))
	if err != nil {
		t.Fatal(err)
	}

	source, err := image.Open(t.Context(), disk)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close() //nolint:errcheck

	var fetched atomic.Int64

	broken := false
	open := func(_ context.Context, partition, segment int) (io.ReadCloser, error) {
		if fetched.Add(1); broken {
			return nil, errors.New("connection lost")
		}

		return noClose{source.Segment(partition, segment)}, nil
	}

	files := newImageFiles(t.Context(), &source.Layout, open)
	defer files.Close()

	items, err := files.list(`\`)
	if err != nil || len(items) != 1 || items[0].Name != "V:" {
		t.Fatalf("drives: %+v, %v", items, err)
	}

	for _, folder := range []string{"", "many", "cloud"} {
		items, err := files.list(`v:\SOURCE\` + folder)
		if err != nil {
			t.Fatal(err)
		}

		var got, want []string
		for _, i := range items {
			got = append(got, i.Name)
		}

		entries, err := os.ReadDir(in(folder))
		if err != nil {
			t.Fatal(err)
		}

		for _, e := range entries {
			want = append(want, e.Name())
		}

		slices.Sort(got)
		slices.Sort(want)

		if !slices.Equal(got, want) {
			t.Errorf("%q lists %d items, want %d", folder, len(got), len(want))
		}
	}

	t.Logf("%d MiB fetched to browse", fetched.Load())

	var last RestoreProgress

	target := filepath.Join(t.TempDir(), "restored")

	problems, err := files.restore(t.Context(), `V:\source`, target, func(p RestoreProgress) { last = p })
	if err != nil {
		t.Fatal(err)
	}

	if len(problems) != 1 || problems[0].Path != `V:\source\cloud\sub\online.txt` {
		t.Errorf("problems: %+v, want only the online file", problems)
	}

	if last.Files < 3000 || last.Files != last.TotalFiles-1 || last.Bytes < 40<<20 {
		t.Errorf("progress: %+v", last)
	}

	count := 0

	if err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}

		got := filepath.Join(target, rel)
		if filepath.Base(path) == "online.txt" {
			if _, err := os.Lstat(got); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the online file was restored (%v)", err)
			}

			return nil
		}

		count++

		link := slices.Contains([]string{"dir-symlink", "file-symlink", "junction"}, rel)
		requireSameMetadata(t, path, got, link)

		if d.IsDir() || link {
			return nil
		}

		want, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		if have, err := os.ReadFile(got); err != nil || !bytes.Equal(have, want) {
			t.Errorf("%s: different contents (%d bytes, want %d), %v", rel, len(have), len(want), err)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	t.Logf("%d items compared, %d MiB fetched", count, fetched.Load())

	one := filepath.Join(t.TempDir(), "one")
	if problems, err := files.restore(t.Context(), `v:\source\STREAMS.txt`, one, nil); err != nil || len(problems) > 0 {
		t.Errorf("restore a file: %v, %v", problems, err)
	}

	requireSameMetadata(t, in("streams.txt"), filepath.Join(one, "streams.txt"), false)

	if _, err := files.restore(t.Context(), `V:\source`, one, nil); !errors.Is(err, ErrTargetNotEmpty) {
		t.Errorf("restore into a used folder: %v", err)
	}

	for path, want := range map[string]string{`V:\source\nothing`: "find", `C:\source`: "C:", `V:\pagefile.sys`: "do not include", `V:\source\cloud\sub\online.txt`: "online"} {
		if _, err := files.restore(t.Context(), path, filepath.Join(t.TempDir(), "x"), nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("restore %s: %v; want an error with %q", path, err, want)
		}
	}

	// Without the server nothing may look restored.
	fresh := newImageFiles(t.Context(), &source.Layout, open)
	defer fresh.Close()

	if _, err := fresh.list(`V:\source`); err != nil {
		t.Fatal(err)
	}

	broken = true
	lost := filepath.Join(t.TempDir(), "lost")

	if _, err := fresh.restore(t.Context(), `V:\source\large.bin`, lost, nil); err == nil || !strings.Contains(err.Error(), "connection lost") {
		t.Errorf("restore without a connection: %v", err)
	}

	if left, err := os.ReadDir(lost); err != nil || len(left) != 0 {
		t.Errorf("%d files were left behind, %v", len(left), err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	broken = false

	if _, err := files.restore(ctx, `V:\source`, filepath.Join(t.TempDir(), "c"), func(RestoreProgress) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled restore: %v", err)
	}
}

// TestSystemImageFiles does the same with the disk that Windows runs from, which
// years of updates have made less tidy than any that a test can set up.
func TestSystemImageFiles(t *testing.T) {
	disk, err := image.SystemDisk()
	if err != nil {
		t.Fatal(err)
	}

	source, err := image.Open(t.Context(), disk)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close() //nolint:errcheck

	var fetched atomic.Int64

	files := newImageFiles(t.Context(), &source.Layout, func(_ context.Context, partition, segment int) (io.ReadCloser, error) {
		fetched.Add(1)
		return noClose{source.Segment(partition, segment)}, nil
	})
	defer files.Close()

	windowsDir := os.Getenv("SystemRoot")

	for _, folder := range []string{filepath.VolumeName(windowsDir), windowsDir, windowsDir + `\System32`} {
		before := fetched.Load()

		items, err := files.list(folder)
		if err != nil || len(items) < 10 {
			t.Fatalf("%s: %d items, %v", folder, len(items), err)
		}

		t.Logf("%s: %d items, %d MiB fetched", folder, len(items), fetched.Load()-before)
	}

	for _, path := range []string{`System32\notepad.exe`, `System32\drivers`, `servicing`, `INF`} {
		before := fetched.Load()
		target := filepath.Join(t.TempDir(), "restored")

		var last RestoreProgress

		problems, err := files.restore(t.Context(), windowsDir+`\`+path, target, func(p RestoreProgress) { last = p })
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}

		for _, p := range problems {
			t.Errorf("%+v", p)
		}

		original := filepath.Join(windowsDir, path)
		if info, err := os.Stat(original); err == nil && !info.IsDir() {
			original = filepath.Dir(original)
		}

		same, skipped := 0, 0

		if err := filepath.WalkDir(target, func(name string, d os.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}

			rel, err := filepath.Rel(target, name)
			if err != nil {
				return err
			}

			// Windows changes some of them in the meantime, or keeps them locked.
			want, err := os.ReadFile(filepath.Join(original, rel))
			a, errA := os.Stat(filepath.Join(original, rel))
			b, errB := os.Stat(name)

			if err != nil || errA != nil || errB != nil || !a.ModTime().Equal(b.ModTime()) {
				skipped++
				return nil
			}

			if got, err := os.ReadFile(name); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s: different contents, %v", rel, err)
			}

			requireSameMetadata(t, filepath.Join(original, rel), name, false)

			same++

			return nil
		}); err != nil {
			t.Error(err)
		}

		if same == 0 {
			t.Errorf("%s: nothing could be compared", path)
		}

		t.Logf("%s: %d files, %d MiB, for which %d MiB were fetched; %d the same, %d not comparable", path, last.Files, last.Bytes>>20, fetched.Load()-before, same, skipped)
	}
}
