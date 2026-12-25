package repo

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const testPassword = "integration-test-only"

// testServer returns a destination in a new, uniquely named folder on the test
// server, deleted afterwards. Tests are skipped when no server is configured.
func testServer(t *testing.T) SFTP {
	t.Helper()

	host := os.Getenv("SHADOWVAULT_TEST_HOST")
	if host == "" {
		t.Skip("SHADOWVAULT_TEST_HOST is not set")
	}

	dst := SFTP{
		Host:     host,
		Port:     22,
		User:     os.Getenv("SHADOWVAULT_TEST_USER"),
		KeyFile:  os.Getenv("SHADOWVAULT_TEST_KEY"),
		HostKeys: strings.Split(os.Getenv("SHADOWVAULT_TEST_HOSTKEYS"), ";"),
		Path:     path.Join(os.Getenv("SHADOWVAULT_TEST_DIR"), "run-"+rand.Text()),
	}

	client := dialSFTP(t, dst)
	if err := client.MkdirAll(dst.Path); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := client.RemoveAll(dst.Path); err != nil {
			t.Errorf("clean up %s: %v", dst.Path, err)
		}
	})

	return dst
}

func dialSFTP(t *testing.T, dst SFTP) *sftp.Client {
	t.Helper()

	cfg, err := dst.clientConfig()
	if err != nil {
		t.Fatal(err)
	}

	conn, err := ssh.Dial("tcp", dst.addr(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	client, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { client.Close(); conn.Close() })

	return client
}

// remoteBytes measures what is stored on the server, independently of Kopia.
func remoteBytes(t *testing.T, dst SFTP) (total int64) {
	t.Helper()

	w := dialSFTP(t, dst).Walk(dst.Path)
	for w.Step() {
		if w.Err() != nil {
			t.Fatal(w.Err())
		}

		if !w.Stat().IsDir() {
			total += w.Stat().Size()
		}
	}

	return total
}

func testLocal(t *testing.T) Local {
	dir := t.TempDir()
	return Local{ConfigFile: filepath.Join(dir, "repo.config"), CacheDir: filepath.Join(dir, "cache")}
}

func newRepo(t *testing.T, dst SFTP) *Repo {
	t.Helper()

	local := testLocal(t)
	if err := Create(t.Context(), dst, local, testPassword); err != nil {
		t.Fatal(err)
	}

	return openRepo(t, local)
}

func openRepo(t *testing.T, local Local) *Repo {
	t.Helper()

	r, err := Open(t.Context(), local, testPassword)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := r.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})

	return r
}

func write(t *testing.T, name string, data []byte) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(name, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func random(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)

	return b
}

// tree describes every entry under root: contents, size, read-only bit, and
// file modification time.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()

	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			out[rel] = "dir"
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return err
		}

		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()

		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return err
		}

		out[rel] = fmt.Sprintf("%x size=%d mode=%v mtime=%v", h.Sum(nil), info.Size(), info.Mode(), info.ModTime().UTC())

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return out
}

func requireSameTree(t *testing.T, want, got map[string]string) {
	t.Helper()

	for name, w := range want {
		if g, ok := got[name]; !ok {
			t.Errorf("missing after restore: %q", name)
		} else if g != w {
			t.Errorf("%q differs:\n want %s\n  got %s", name, w, g)
		}
	}

	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected after restore: %q", name)
		}
	}
}

func TestBackupRestore(t *testing.T) {
	t.Parallel()

	dst := testServer(t)
	src := filepath.Join(t.TempDir(), "source")

	write(t, filepath.Join(src, "big.bin"), random(24<<20))
	write(t, filepath.Join(src, "empty.txt"), nil)
	write(t, filepath.Join(src, strings.Repeat("n", 251)+".txt"), []byte("longest possible name"))
	write(t, filepath.Join(src, ".kopiaignore"), []byte("*.txt\n"))
	write(t, filepath.Join(src, "Ünïcode 日本語 🎄.txt"), []byte("unicode name"))
	write(t, filepath.Join(src, "text.log"), bytes.Repeat([]byte("compressible line\n"), 100_000))
	write(t, filepath.Join(src, strings.Repeat("d", 100), strings.Repeat("e", 100), strings.Repeat("f", 100), "deep.txt"), []byte("path over 260 characters"))

	for i := range 200 {
		write(t, filepath.Join(src, "small", fmt.Sprintf("%03d.dat", i)), random(1000+i))
	}

	if err := os.MkdirAll(filepath.Join(src, "empty-dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	readOnly := filepath.Join(src, "read-only.txt")
	write(t, readOnly, []byte("read only"))

	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(readOnly, old, old); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(readOnly, 0o444); err != nil {
		t.Fatal(err)
	}

	r := newRepo(t, dst)

	snap, err := r.Backup(t.Context(), src, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Restore as a different machine would: a new connection and an empty cache.
	other := testLocal(t)
	if err := Connect(t.Context(), dst, other, testPassword); err != nil {
		t.Fatal(err)
	}

	r2 := openRepo(t, other)

	list, err := r2.Snapshots(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if len(list) != 1 || list[0].ID != snap.ID {
		t.Fatalf("snapshots = %+v, want only %s", list, snap.ID)
	}

	target := filepath.Join(t.TempDir(), "restored")
	restoreTo(t, r2, snap.ID, "", target)

	want := tree(t, src)
	requireSameTree(t, want, tree(t, target))
	t.Logf("%d entries compared, %d bytes in source, %d uploaded", len(want), snap.Bytes, snap.Uploaded)

	if _, err := r2.Restore(t.Context(), snap.ID, "", target, nil); !errors.Is(err, ErrTargetNotEmpty) {
		t.Errorf("restore into a folder with files: %v, want ErrTargetNotEmpty", err)
	}
}

func TestIncrementalUploadsOnlyDelta(t *testing.T) {
	t.Parallel()

	const size = 96 << 20

	dst := testServer(t)
	src := filepath.Join(t.TempDir(), "source")
	big := filepath.Join(src, "big.bin")
	data := random(size)

	write(t, big, data)
	write(t, filepath.Join(src, "other.bin"), random(4<<20))

	r := withoutShadows(newRepo(t, dst))

	backup := func(what string) (Snapshot, int64) {
		t.Helper()

		before := remoteBytes(t, dst)

		s, err := r.Backup(t.Context(), src, nil)
		if err != nil {
			t.Fatal(err)
		}

		grew := remoteBytes(t, dst) - before
		t.Logf("%-28s uploaded %10d, server grew %10d", what, s.Uploaded, grew)

		return s, grew
	}

	first, grew := backup("first backup")
	if grew < size {
		t.Errorf("first backup of random data grew the server by %d, less than its size", grew)
	}

	want1 := tree(t, src)

	if _, grew = backup("no changes"); grew > 1<<20 {
		t.Errorf("unchanged backup grew the server by %d", grew)
	}

	// Insert rather than overwrite: everything after the edit shifts, which
	// only content-defined chunking handles well.
	data = append(data[:size/2:size/2], append([]byte("inserted"), data[size/2:]...)...)
	write(t, big, data)

	want2 := tree(t, src)

	last, grew := backup("8 bytes inserted mid-file")
	if grew > 12<<20 {
		t.Errorf("small edit grew the server by %d", grew)
	}

	if err := os.Rename(big, filepath.Join(src, "renamed.bin")); err != nil {
		t.Fatal(err)
	}

	if _, grew = backup("file renamed"); grew > 1<<20 {
		t.Errorf("rename grew the server by %d", grew)
	}

	for _, c := range []struct {
		id   string
		want map[string]string
	}{{first.ID, want1}, {last.ID, want2}} {
		target := filepath.Join(t.TempDir(), "restored")
		restoreTo(t, r, c.id, "", target)

		requireSameTree(t, c.want, tree(t, target))
	}
}

func TestRejectsBadConnections(t *testing.T) {
	t.Parallel()

	dst := testServer(t)

	if err := Connect(t.Context(), dst, testLocal(t), testPassword); !errors.Is(err, ErrNotFound) {
		t.Errorf("connect to empty folder: %v, want ErrNotFound", err)
	}

	newRepo(t, dst)

	if err := Connect(t.Context(), dst, testLocal(t), "wrong"); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("wrong password: %v, want ErrWrongPassword", err)
	}

	if err := Create(t.Context(), dst, testLocal(t), testPassword); !errors.Is(err, ErrAlreadyExists) {
		t.Errorf("create twice: %v, want ErrAlreadyExists", err)
	}

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}

	bad := dst
	bad.HostKeys = []string{string(ssh.MarshalAuthorizedKey(key))}

	if err := Connect(t.Context(), bad, testLocal(t), testPassword); !errors.Is(err, ErrHostKeyMismatch) {
		t.Errorf("wrong host key: %v, want ErrHostKeyMismatch", err)
	}
}

func restoreTo(t *testing.T, r *Repo, id, sub, target string) {
	t.Helper()

	problems, err := r.Restore(t.Context(), id, sub, target, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range problems {
		t.Errorf("restore problem: %+v", p)
	}
}

func TestUnreadableFileIsSkippedAndReported(t *testing.T) {
	t.Parallel()

	r := withoutShadows(newRepo(t, testServer(t)))
	src := t.TempDir()
	write(t, filepath.Join(src, "ok.txt"), []byte("ok"))
	lockFile(t, filepath.Join(src, "sub", "locked.txt"))

	s, err := r.Backup(t.Context(), src, nil)
	if err != nil {
		t.Fatal(err)
	}

	list, err := r.Snapshots(t.Context())
	if err != nil || len(list) != 1 {
		t.Fatalf("snapshots = %v, %v; want one", list, err)
	}

	for _, got := range []Snapshot{s, list[0]} {
		if got.ProblemCount != 1 || len(got.Problems) != 1 || got.Problems[0].Path != `sub\locked.txt` || got.Problems[0].Error == "" {
			t.Errorf("problems = %d %+v, want only sub\\locked.txt", got.ProblemCount, got.Problems)
		}
	}

	target := filepath.Join(t.TempDir(), "restored")
	restoreTo(t, r, s.ID, "", target)

	if got := tree(t, target); len(got) != 3 || got["ok.txt"] == "" {
		t.Errorf("restored %v, want the root, sub and ok.txt", got)
	}

	if _, err := r.Backup(t.Context(), filepath.Join(src, "missing"), nil); err == nil {
		t.Error("backing up a missing source succeeded")
	}
}
