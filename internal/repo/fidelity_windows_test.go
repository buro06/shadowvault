package repo

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"shadowvault/internal/ntfs"
)

func command(t *testing.T, name string, args ...string) {
	t.Helper()

	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v %s", name, args, err, out)
	}
}

func setAttributes(t *testing.T, name string, attr uint32) {
	t.Helper()

	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}

	if err := windows.SetFileAttributes(p, attr); err != nil {
		t.Fatal(err)
	}
}

// requireSameMetadata compares two items using a fresh capture of each.
func requireSameMetadata(t *testing.T, want, got string, link bool) {
	t.Helper()

	capture := ntfs.Capture
	if link {
		capture = ntfs.CaptureLink
	}

	w, err := capture(want)
	if err != nil {
		t.Fatal(err)
	}

	g, err := capture(got)
	if err != nil {
		t.Fatal(err)
	}

	name := filepath.Base(want)

	if !bytes.Equal(w.Security, g.Security) {
		t.Errorf("%s: permissions differ:\n want %s\n  got %s", name, sddl(t, want), sddl(t, got))
	}

	const compared = windows.FILE_ATTRIBUTE_READONLY | windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_SYSTEM | windows.FILE_ATTRIBUTE_DIRECTORY
	if w.Attr&compared != g.Attr&compared {
		t.Errorf("%s: attributes %#x, want %#x", name, g.Attr, w.Attr)
	}

	if w.Created != g.Created || w.Modified != g.Modified {
		t.Errorf("%s: times %d/%d, want %d/%d", name, g.Created, g.Modified, w.Created, w.Modified)
	}

	if !bytes.Equal(w.Reparse, g.Reparse) {
		t.Errorf("%s: link differs", name)
	}

	if len(w.Streams) != len(g.Streams) {
		t.Errorf("%s: streams %v, want %v", name, g.Streams, w.Streams)
		return
	}

	for _, s := range w.Streams {
		a, errA := os.ReadFile(ntfs.LongPath(want) + s.Name)
		b, errB := os.ReadFile(ntfs.LongPath(got) + s.Name)

		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			t.Errorf("%s: stream %s differs (%v, %v)", name, s.Name, errA, errB)
		}
	}
}

func sddl(t *testing.T, name string) string {
	t.Helper()

	sd, err := windows.GetNamedSecurityInfo(name, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.GROUP_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err.Error()
	}

	return sd.String()
}

func TestNTFSMetadata(t *testing.T) {
	t.Parallel()

	r := newRepo(t, testServer(t))
	src := filepath.Join(t.TempDir(), "source")
	in := func(name string) string { return filepath.Join(src, name) }

	write(t, in("plain.txt"), []byte("plain"))
	write(t, in("streams.txt"), []byte("main stream"))
	write(t, in("streams.txt:Zone.Identifier"), []byte("[ZoneTransfer]\r\nZoneId=3\r\n"))
	write(t, in("streams.txt:large"), random(3<<20))
	write(t, in("streams.txt:empty"), nil)
	write(t, in(`folder\inside.txt`), []byte("inside"))
	write(t, in("folder:note"), []byte("stream on a folder"))
	write(t, in("denied.txt"), []byte("nobody may read this"))
	write(t, in("other-owner.txt"), []byte("owned by SYSTEM"))
	write(t, in("hidden.txt"), []byte("hidden"))
	write(t, in("hidden.txt:s"), []byte("stream on a read-only file"))

	// The link points at a folder that sorts after it, so it is restored before
	// its target exists.
	write(t, in(`zz-target\file.txt`), []byte("target"))

	if err := os.Symlink("zz-target", in("dir-symlink")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("plain.txt", in("file-symlink")); err != nil {
		t.Fatal(err)
	}

	command(t, "cmd", "/c", "mklink", "/J", in("junction"), in("zz-target"))

	command(t, "icacls", in("folder"), "/inheritance:d", "/grant", "*S-1-5-32-546:(OI)(CI)R")
	command(t, "icacls", in("other-owner.txt"), "/setowner", "*S-1-5-18")
	command(t, "icacls", in("denied.txt"), "/inheritance:r", "/grant:r", "*S-1-5-18:F")
	setAttributes(t, in("hidden.txt"), windows.FILE_ATTRIBUTE_HIDDEN|windows.FILE_ATTRIBUTE_SYSTEM|windows.FILE_ATTRIBUTE_READONLY)

	snap, err := r.Backup(t.Context(), src, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range snap.Problems {
		t.Errorf("backup problem: %+v", p)
	}

	target := filepath.Join(t.TempDir(), "restored")
	restoreTo(t, r, snap.ID, "", target)

	for _, name := range []string{"", "plain.txt", "streams.txt", "folder", `folder\inside.txt`, "denied.txt", "other-owner.txt", "hidden.txt", "zz-target"} {
		requireSameMetadata(t, in(name), filepath.Join(target, name), false)
	}

	for _, name := range []string{"dir-symlink", "file-symlink", "junction"} {
		requireSameMetadata(t, in(name), filepath.Join(target, name), true)
	}

	for name, want := range map[string]string{`dir-symlink\file.txt`: "target", "file-symlink": "plain", "denied.txt": "nobody may read this"} {
		if got, err := os.ReadFile(filepath.Join(target, name)); err != nil || string(got) != want {
			t.Errorf("read %s after restore: %q, %v", name, got, err)
		}
	}

	// Restoring part of a snapshot, with the path typed in a different case.
	part := filepath.Join(t.TempDir(), "part")
	restoreTo(t, r, snap.ID, `FOLDER`, part)
	requireSameMetadata(t, in(`folder\inside.txt`), filepath.Join(part, "inside.txt"), false)

	one := filepath.Join(t.TempDir(), "one")
	restoreTo(t, r, snap.ID, `streams.txt`, one)
	requireSameMetadata(t, in("streams.txt"), filepath.Join(one, "streams.txt"), false)

	// A changed stream must be saved even though the file's own size and
	// modification time are unchanged.
	info, err := os.Stat(in("streams.txt"))
	if err != nil {
		t.Fatal(err)
	}

	write(t, in("streams.txt:Zone.Identifier"), []byte("[ZoneTransfer]\r\nZoneId=4\r\n"))

	if err := os.Chtimes(in("streams.txt"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	if snap, err = r.Backup(t.Context(), src, nil); err != nil {
		t.Fatal(err)
	}

	two := filepath.Join(t.TempDir(), "two")
	restoreTo(t, r, snap.ID, `streams.txt`, two)
	requireSameMetadata(t, in("streams.txt"), filepath.Join(two, "streams.txt"), false)

	if tag := binary.LittleEndian.Uint32(must(ntfs.CaptureLink(in("junction"))).Reparse); tag != windows.IO_REPARSE_TAG_MOUNT_POINT {
		t.Errorf("test junction has tag %#x", tag)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}

	return v
}

func TestSingleFileSource(t *testing.T) {
	t.Parallel()

	r := newRepo(t, testServer(t))
	src := filepath.Join(t.TempDir(), "One File.txt")
	write(t, src, []byte("contents"))
	write(t, src+":extra", []byte("stream"))

	a, err := r.Backup(t.Context(), src, nil)
	if err != nil {
		t.Fatal(err)
	}

	if a.Files != 1 || a.Bytes != 8 {
		t.Errorf("snapshot has %d files, %d bytes; want 1 and 8", a.Files, a.Bytes)
	}

	b, err := r.Backup(t.Context(), filepath.Join(filepath.Dir(src), "ONE FILE.TXT"), nil)
	if err != nil {
		t.Fatal(err)
	}

	if a.Source != b.Source {
		t.Errorf("different case made a second history: %q and %q", a.Source, b.Source)
	}

	target := filepath.Join(t.TempDir(), "restored")
	restoreTo(t, r, a.ID, "", target)
	requireSameMetadata(t, src, filepath.Join(target, "One File.txt"), false)
}
