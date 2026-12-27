package repo

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"shadowvault/internal/vss"
)

// withoutShadows makes r read files directly. Tests about other things use it,
// because Windows makes shadow copies one at a time and takes seconds for each.
func withoutShadows(r *Repo) *Repo {
	r.shadow = func(context.Context, string) (shadowCopy, error) { return shadowCopy{}, vss.ErrUnsupported }
	return r
}

// newDrive attaches a small virtual disk under a drive letter that is not in use.
func newDrive(t *testing.T, letter, fileSystem string) string {
	t.Helper()

	root := letter + `:\`
	if _, err := os.Stat(root); err == nil {
		t.Fatalf("drive %s is already in use", root)
	}

	disk := filepath.Join(t.TempDir(), "disk.vhdx")

	diskpart := func(commands ...string) {
		t.Helper()

		script := filepath.Join(t.TempDir(), "script.txt")
		write(t, script, []byte(strings.Join(commands, "\r\n")))

		if out, err := exec.Command("diskpart", "/s", script).CombinedOutput(); err != nil {
			t.Fatalf("diskpart: %v\n%s", err, out)
		}
	}

	diskpart(`create vdisk file="` + disk + `" maximum=1024 type=expandable`)
	diskpart(`select vdisk file="`+disk+`"`, "attach vdisk")
	t.Cleanup(func() { diskpart(`select vdisk file="`+disk+`"`, "detach vdisk") })
	diskpart(`select vdisk file="`+disk+`"`, "create partition primary", "format fs="+fileSystem+" quick", "assign letter="+letter)

	return root
}

func requireNoProblems(t *testing.T, s Snapshot) {
	t.Helper()

	for _, p := range s.Problems {
		t.Errorf("backup problem: %+v", p)
	}

	for _, n := range s.Notes {
		t.Errorf("backup note: %s", n)
	}
}

func requireContents(t *testing.T, name, want string) {
	t.Helper()

	if got, err := os.ReadFile(name); err != nil || string(got) != want {
		t.Errorf("%s = %.40q, %v; want %.40q", name, got, err, want)
	}
}

func TestOpenFiles(t *testing.T) {
	t.Parallel()

	t.Run("journal", func(t *testing.T) { t.Parallel(); testOpenFiles(t, t.TempDir()) })
	t.Run("no journal", func(t *testing.T) { t.Parallel(); testOpenFiles(t, newDrive(t, "Q", "ntfs")) })
}

func testOpenFiles(t *testing.T, base string) {
	r := newRepo(t, testServer(t))

	var device string

	r.shadow = func(ctx context.Context, path string) (shadowCopy, error) {
		s, err := makeShadow(ctx, path)
		if err == nil {
			device = s.path
		}

		return s, err
	}

	src := filepath.Join(base, "source")
	lockFile(t, filepath.Join(src, "sub", "locked.txt"))

	growing, err := os.Create(filepath.Join(src, "growing.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer growing.Close()

	// A file changed through memory, as databases do, keeps its size.
	mapped := filepath.Join(src, "mapped.bin")
	write(t, mapped, make([]byte, 4096))

	f, err := os.OpenFile(mapped, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	m, err := windows.CreateFileMapping(windows.Handle(f.Fd()), nil, windows.PAGE_READWRITE, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(m)

	addr, err := windows.MapViewOfFile(m, windows.FILE_MAP_WRITE, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.UnmapViewOfFile(addr)

	// A change that puts the old modification time back.
	dated := filepath.Join(src, "dated.txt")
	when := time.Now().Add(-time.Hour)

	// Reaching the source through a junction must still find its real drive.
	link := filepath.Join(base, "link")
	command(t, "cmd", "/c", "mklink", "/J", link, base)

	want := ""

	// Neither file is closed between backups, so nothing tells Windows to
	// update what it records about them.
	for _, text := range []string{"one", "two", "three"} {
		want += text

		if _, err := growing.WriteString(text); err != nil {
			t.Fatal(err)
		}

		write(t, dated, []byte(text[:3]))

		if err := os.Chtimes(dated, when, when); err != nil {
			t.Fatal(err)
		}

		view := unsafe.Slice(*(**byte)(unsafe.Pointer(&addr)), 4096)
		copy(view, text)

		snap, err := r.Backup(t.Context(), filepath.Join(link, "source"), nil)
		if err != nil {
			t.Fatal(err)
		}

		requireNoProblems(t, snap)

		target := filepath.Join(t.TempDir(), "restored")
		restoreTo(t, r, snap.ID, "", target)
		requireContents(t, filepath.Join(target, "sub", "locked.txt"), "locked")
		requireContents(t, filepath.Join(target, "growing.txt"), want)
		requireContents(t, filepath.Join(target, "mapped.bin"), string(view))
		requireContents(t, filepath.Join(target, "dated.txt"), text[:3])

		if !strings.HasPrefix(device, `\\?\GLOBALROOT\Device\HarddiskVolumeShadowCopy`) {
			t.Fatalf("read from %q, want a shadow copy", device)
		}

		// Windows can take a moment to finish deleting it when it is busy.
		for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
			if _, err := os.Lstat(device); err != nil {
				t.Logf("shadow copy gone %v after the backup", time.Since(start).Round(time.Millisecond))
				break
			}

			if time.Since(start) > 30*time.Second {
				t.Errorf("%s still exists after the backup", device)
				break
			}
		}
	}
}

func TestWholeDrive(t *testing.T) {
	t.Parallel()

	r := newRepo(t, testServer(t))
	root := newDrive(t, "R", "ntfs")

	write(t, root+"top.txt", []byte("top"))
	write(t, root+"PageFile.sys", []byte("memory"))
	write(t, root+"hiberfil.sys", []byte("memory"))
	write(t, root+`sub\pagefile.sys`, []byte("an ordinary file"))
	write(t, root+"top.txt:stream", []byte("stream"))
	lockFile(t, root+`sub\locked.txt`)

	shadow := r.shadow

	// Directly first: an unchanged file is not opened again, so its lock would
	// go unnoticed the second time.
	for _, live := range []bool{true, false} {
		if withoutShadows(r); !live {
			r.shadow = shadow
		}

		snap, err := r.Backup(t.Context(), root, nil)
		if err != nil {
			t.Fatal(err)
		}

		target := filepath.Join(t.TempDir(), "restored")
		restoreTo(t, r, snap.ID, "", target)

		requireContents(t, filepath.Join(target, "top.txt"), "top")
		requireContents(t, filepath.Join(target, "top.txt:stream"), "stream")
		requireContents(t, filepath.Join(target, `sub\pagefile.sys`), "an ordinary file")

		if live {
			if len(snap.Problems) != 1 || snap.Problems[0].Path != `sub\locked.txt` {
				t.Errorf("problems = %+v, want only the locked file", snap.Problems)
			}
		} else {
			requireNoProblems(t, snap)
			requireContents(t, filepath.Join(target, `sub\locked.txt`), "locked")
		}

		for _, name := range skippedInRoot {
			if _, err := os.Lstat(filepath.Join(target, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s was backed up (%v)", name, err)
			}
		}

		p, err := windows.UTF16PtrFromString(target)
		if err != nil {
			t.Fatal(err)
		}

		if a, err := windows.GetFileAttributes(p); err != nil || a&(windows.FILE_ATTRIBUTE_HIDDEN|windows.FILE_ATTRIBUTE_SYSTEM) != 0 {
			t.Errorf("restored folder has attributes %#x, %v; want it visible", a, err)
		}
	}
}

// A drive that cannot have shadow copies is still backed up, with a note.
func TestDriveWithoutShadowCopies(t *testing.T) {
	t.Parallel()

	r := newRepo(t, testServer(t))
	root := newDrive(t, "S", "fat32")
	write(t, root+`folder\file.txt`, []byte("contents"))

	snap, err := r.Backup(t.Context(), root+"folder", nil)
	if err != nil {
		t.Fatal(err)
	}

	list, err := r.Snapshots(t.Context())
	if err != nil || len(list) != 1 {
		t.Fatalf("snapshots = %v, %v; want one", list, err)
	}

	for _, s := range []Snapshot{snap, list[0]} {
		if len(s.Problems) != 0 || len(s.Notes) != 1 || !strings.Contains(s.Notes[0], "does not support shadow copies") {
			t.Errorf("problems %+v, notes %q; want only a note about shadow copies", s.Problems, s.Notes)
		}
	}

	target := filepath.Join(t.TempDir(), "restored")
	restoreTo(t, r, snap.ID, "", target)
	requireContents(t, filepath.Join(target, "file.txt"), "contents")
}

func TestShadowCopyFailures(t *testing.T) {
	t.Parallel()

	r := newRepo(t, testServer(t))
	src := t.TempDir()
	write(t, filepath.Join(src, "file.bin"), random(5<<20))

	// Lost while files are being read.
	r.shadow = func(ctx context.Context, path string) (shadowCopy, error) {
		s, err := makeShadow(ctx, path)
		if err != nil {
			return s, err
		}

		check, remove := s.check, s.close
		s.check = func() error { return errors.Join(remove(), check()) }
		s.close = func() error { return nil }

		return s, nil
	}

	if _, err := r.Backup(t.Context(), src, nil); err == nil || !strings.Contains(err.Error(), "shadow copy was lost") {
		t.Errorf("backup from a lost shadow copy: %v, want an error saying so", err)
	}

	if list, err := r.Snapshots(t.Context()); err != nil || len(list) != 0 {
		t.Errorf("snapshots = %v, %v; want none", list, err)
	}

	// Refused by a drive that should support it: back up anyway, but say so.
	r.shadow = func(context.Context, string) (shadowCopy, error) { return shadowCopy{}, errors.New("refused") }

	snap, err := r.Backup(t.Context(), src, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(snap.Problems) != 1 || snap.Problems[0].Path != noShadow || !strings.Contains(snap.Problems[0].Error, "refused") {
		t.Errorf("problems = %+v, want one about the shadow copy", snap.Problems)
	}

	ctx, cancel := context.WithCancel(t.Context())
	r.shadow = func(ctx context.Context, path string) (shadowCopy, error) {
		cancel()
		return makeShadow(ctx, path)
	}

	if _, err := r.Backup(ctx, src, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled backup: %v, want context.Canceled", err)
	}
}

// OneDrive marks its files in a way that depends on its driver, which does not
// work inside shadow copies. Files present on this computer must be saved;
// files that are only online must be reported, never saved as empty.
func TestCloudFiles(t *testing.T) {
	t.Parallel()

	r := newRepo(t, testServer(t))
	src := filepath.Join(t.TempDir(), "cloud")
	full, online := filepath.Join(src, "sub", "full.txt"), filepath.Join(src, "sub", "online.txt")
	write(t, full, []byte("on this computer"))
	write(t, online, make([]byte, 100_000))

	makeCloudFolder(t, src, full, online)

	snap, err := r.Backup(t.Context(), src, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(snap.Problems) != 1 || snap.Problems[0].Path != `sub\online.txt` {
		t.Errorf("problems = %+v, want only the online file", snap.Problems)
	}

	target := filepath.Join(t.TempDir(), "restored")
	restoreTo(t, r, snap.ID, "", target)
	requireContents(t, filepath.Join(target, "sub", "full.txt"), "on this computer")

	if _, err := os.Lstat(filepath.Join(target, "sub", "online.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the online file was restored (%v)", err)
	}
}

// makeCloudFolder makes a folder look like OneDrive's. The files are in the same
// folder below it; the contents of the second are removed.
func makeCloudFolder(t *testing.T, src, full, online string) {
	t.Helper()

	ptr := func(s string) *uint16 {
		p, err := windows.UTF16PtrFromString(s)
		if err != nil {
			t.Fatal(err)
		}

		return p
	}
	api := windows.NewLazySystemDLL("cldapi.dll")

	registration := struct {
		Size          uint32
		Name, Version *uint16
		RootID        *byte
		RootIDSize    uint32
		FileID        *byte
		FileIDSize    uint32
		Provider      windows.GUID
	}{Name: ptr("shadowvault-test"), Version: ptr("1"), Provider: windows.GUID{Data1: 0x5afe1234}}
	registration.Size = uint32(unsafe.Sizeof(registration))

	policies := struct {
		Size                           uint32
		Hydration, HydrationModifier   uint16
		Population, PopulationModifier uint16
		InSync, HardLink, Placeholders uint32
	}{Hydration: 2, Population: 3}
	policies.Size = uint32(unsafe.Sizeof(policies))

	if r, _, _ := api.NewProc("CfRegisterSyncRoot").Call(uintptr(unsafe.Pointer(ptr(src))), uintptr(unsafe.Pointer(&registration)), uintptr(unsafe.Pointer(&policies)), 0); r != 0 {
		t.Fatalf("CfRegisterSyncRoot: %#x", r)
	}

	t.Cleanup(func() { api.NewProc("CfUnregisterSyncRoot").Call(uintptr(unsafe.Pointer(ptr(src)))) })

	const (
		inSync    = 1
		dehydrate = 2
	)

	for name, flags := range map[string]uintptr{full: inSync, online: inSync | dehydrate, filepath.Dir(full): inSync} {
		h, err := windows.CreateFile(ptr(name), windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			t.Fatal(err)
		}

		id := [2]byte{'i', 'd'}
		res, _, _ := api.NewProc("CfConvertToPlaceholder").Call(uintptr(h), uintptr(unsafe.Pointer(&id)), 2, flags, 0, 0)
		windows.CloseHandle(h)

		if res != 0 {
			t.Fatalf("CfConvertToPlaceholder %s: %#x", name, res)
		}
	}
}
