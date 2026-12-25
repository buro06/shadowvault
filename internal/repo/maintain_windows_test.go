package repo

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kopia/kopia/fs"
	kopia "github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/pkg/sftp"
)

// TestMain lets the test binary act as a separate process that can be killed.
func TestMain(m *testing.M) {
	job := os.Getenv("SHADOWVAULT_TEST_JOB")
	if job == "" {
		os.Exit(m.Run())
	}

	ctx := context.Background()
	r, err := Open(ctx, Local{ConfigFile: os.Args[1]}, testPassword)

	if err == nil && job == "backup" {
		_, err = r.Backup(ctx, os.Args[2], nil)
	} else if err == nil {
		_, err = r.prune(ctx, false, maintenance.SafetyNone)
	}

	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}

	os.Exit(0)
}

func startJob(t *testing.T, job string, args ...string) *exec.Cmd {
	t.Helper()

	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "SHADOWVAULT_TEST_JOB="+job)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	return cmd
}

func requireHealthy(t *testing.T, local Local) VerifyResult {
	t.Helper()

	r, err := OpenUncached(t.Context(), local, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(context.Background())

	res, err := r.Verify(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range res.Errors {
		t.Errorf("damage: %s", e)
	}

	return res
}

// setAge moves a snapshot into the past.
func setAge(t *testing.T, r *Repo, id string, age time.Duration) {
	t.Helper()

	err := kopia.WriteSession(t.Context(), r.rep, kopia.WriteSessionOptions{}, func(ctx context.Context, w kopia.RepositoryWriter) error {
		m, err := snapshot.LoadSnapshot(ctx, w, manifest.ID(id))
		if err != nil {
			return err
		}

		at := fs.UTCTimestampFromTime(time.Now().Add(-age))
		m.StartTime, m.EndTime = at, at

		return snapshot.UpdateSnapshot(ctx, w, m)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRetentionAndPrune(t *testing.T) {
	t.Parallel()

	dst := testServer(t)
	local := testLocal(t)

	if err := Create(t.Context(), dst, local, testPassword); err != nil {
		t.Fatal(err)
	}

	r := withoutShadows(openRepo(t, local))

	if got, err := r.Retention(t.Context()); err != nil || got != DefaultRetention {
		t.Errorf("new repository keeps %+v, %v; want %+v", got, err, DefaultRetention)
	}

	if err := r.SetRetention(t.Context(), Retention{}); err == nil {
		t.Error("a policy that keeps nothing was accepted")
	}

	src := t.TempDir()

	// Kopia stores data in pack files of about 20 MiB. It keeps repacking the
	// last, partly filled one, which resets the age of deleted data inside, so
	// up to about one pack of it can linger. Snapshots must be larger than that
	// for the result to mean anything.
	const (
		snapshotSize = 24 << 20
		packSize     = 20 << 20
		wantFreed    = 3*snapshotSize - packSize - 4<<20
	)

	// Six snapshots 0, 1, 2, ... days old, each with its own data.
	for days := range 6 {
		write(t, filepath.Join(src, "data.bin"), random(snapshotSize))
		write(t, filepath.Join(src, "data.bin:stream"), fmt.Appendf(nil, "stream %d", days))

		s, err := r.Backup(t.Context(), src, nil)
		if err != nil {
			t.Fatal(err)
		}

		setAge(t, r, s.ID, time.Duration(days)*24*time.Hour)
	}

	want := Retention{Last: 1, Daily: 3}
	if err := r.SetRetention(t.Context(), want); err != nil {
		t.Fatal(err)
	}

	if got, err := r.Retention(t.Context()); err != nil || got != want {
		t.Errorf("retention = %+v, %v; want %+v", got, err, want)
	}

	count := func() int {
		t.Helper()

		l, err := r.Snapshots(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		return len(l)
	}

	if res, err := r.Prune(t.Context(), true); err != nil || len(res.Expired) != 3 || count() != 6 {
		t.Errorf("dry run: %d expired, %d left, %v; want 3 and 6", len(res.Expired), count(), err)
	}

	before := remoteBytes(t, dst)

	// The normal safety rules, with hours scaled down to seconds. They need
	// several passes to free space.
	scaled := maintenance.SafetyFull
	scaled.PackDeleteMinAge = 3 * time.Second
	scaled.DropContentFromIndexExtraMargin = time.Second
	scaled.MarginBetweenSnapshotGC = 2 * time.Second
	scaled.MinContentAgeSubjectToGC = 3 * time.Second
	scaled.RewriteMinAge = 2 * time.Second
	scaled.MinRewriteToOrphanDeletionDelay = time.Second

	res, err := r.prune(t.Context(), false, scaled)
	if err != nil {
		t.Fatal(err)
	}

	if len(res.Expired) != 3 || count() != 3 || res.CleanupOwner != "" {
		t.Errorf("prune: %d expired, %d left, owner %q; want 3, 3 and none", len(res.Expired), count(), res.CleanupOwner)
	}

	var freed int64

	passes := 1
	for ; passes < 12 && freed < wantFreed; passes++ {
		time.Sleep(3 * time.Second)

		if _, err := r.prune(t.Context(), false, scaled); err != nil {
			t.Fatal(err)
		}

		freed = before - remoteBytes(t, dst)
	}

	t.Logf("%d prune passes freed %d of %d bytes", passes, freed, before)

	if freed < wantFreed {
		t.Errorf("prune freed %d bytes, want at least %d", freed, wantFreed)
	}

	requireHealthy(t, local)

	// The oldest survivor must still be complete, streams included.
	list, err := r.Snapshots(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(t.TempDir(), "restored")
	restoreTo(t, r, list[0].ID, "", target)

	if b, err := os.ReadFile(filepath.Join(target, "data.bin:stream")); err != nil || string(b) != "stream 2" {
		t.Errorf("oldest survivor's stream = %q, %v; want \"stream 2\"", b, err)
	}

	// The normal, safe mode must run without error too.
	if _, err := r.Prune(t.Context(), false); err != nil {
		t.Error(err)
	}
}

func TestVerifyDetectsDamage(t *testing.T) {
	t.Parallel()

	dst := testServer(t)
	local := testLocal(t)

	if err := Create(t.Context(), dst, local, testPassword); err != nil {
		t.Fatal(err)
	}

	r := withoutShadows(openRepo(t, local))
	src := t.TempDir()
	write(t, filepath.Join(src, "data.bin"), random(30<<20))

	if _, err := r.Backup(t.Context(), src, nil); err != nil {
		t.Fatal(err)
	}

	if res := requireHealthy(t, local); res.Snapshots != 1 || res.BytesRead < 30<<20 {
		t.Errorf("verify read %d bytes of %d snapshots", res.BytesRead, res.Snapshots)
	}

	client := dialSFTP(t, dst)
	pack := largestPack(t, client, dst.Path)

	// Change bytes in the middle, keeping the size.
	f, err := client.OpenFile(pack, os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteAt(random(64), 5<<20); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	u, err := OpenUncached(t.Context(), local, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close(context.Background())

	if res, err := u.Verify(t.Context(), true); err != nil || len(res.Errors) == 0 {
		t.Errorf("full verify missed changed data (%v)", err)
	}

	if err := client.Remove(pack); err != nil {
		t.Fatal(err)
	}

	if res, err := u.Verify(t.Context(), false); err != nil || len(res.Errors) == 0 {
		t.Errorf("quick verify missed a deleted file (%v)", err)
	}
}

func largestPack(t *testing.T, client *sftp.Client, dir string) (name string) {
	t.Helper()

	var size int64

	for w := client.Walk(dir); w.Step(); {
		if w.Err() != nil {
			t.Fatal(w.Err())
		}

		if !w.Stat().IsDir() && w.Stat().Size() > size {
			name, size = w.Path(), w.Stat().Size()
		}
	}

	return name
}

func TestKilledBackup(t *testing.T) {
	t.Parallel()

	dst := testServer(t)
	local := testLocal(t)

	if err := Create(t.Context(), dst, local, testPassword); err != nil {
		t.Fatal(err)
	}

	r := openRepo(t, local)
	src := filepath.Join(t.TempDir(), "source")
	write(t, filepath.Join(src, "first.txt"), []byte("first"))

	if _, err := r.Backup(t.Context(), src, nil); err != nil {
		t.Fatal(err)
	}

	for i := range 4 {
		write(t, filepath.Join(src, fmt.Sprintf("%d.bin", i)), random(100<<20))
	}

	cmd := startJob(t, "backup", local.ConfigFile, src)

	for deadline := time.Now().Add(time.Minute); remoteBytes(t, dst) < 60<<20; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("backup did not upload in time")
		}
	}

	cmd.Process.Kill()

	if err := cmd.Wait(); err == nil {
		t.Fatal("the backup finished before it could be killed; the test proves nothing")
	}

	stale := func() int {
		names, err := filepath.Glob(filepath.Join(filepath.Dir(local.ConfigFile), tempPrefix+"*"))
		if err != nil {
			t.Fatal(err)
		}

		return len(names)
	}

	if stale() != 1 {
		t.Errorf("%d temporary files after the kill, want 1", stale())
	}

	// A running backup's file must survive another backup's cleanup.
	live, err := os.CreateTemp(r.dir, tempPrefix+"*")
	if err != nil {
		t.Fatal(err)
	}

	r.removeStaleTemp()

	if _, err := os.Stat(live.Name()); err != nil || stale() != 1 {
		t.Errorf("cleanup left %d files, want only the open one (%v)", stale(), err)
	}

	live.Close()

	t.Logf("killed with %d of %d bytes on the server", remoteBytes(t, dst), 400<<20)

	if res := requireHealthy(t, local); res.Snapshots != 1 {
		t.Errorf("%d snapshots after the kill, want 1", res.Snapshots)
	}

	s, err := r.Backup(t.Context(), src, nil)
	if err != nil {
		t.Fatal(err)
	}

	if stale() != 0 {
		t.Errorf("%d temporary files left after a backup", stale())
	}

	requireHealthy(t, local)

	target := filepath.Join(t.TempDir(), "restored")
	restoreTo(t, r, s.ID, "", target)
	requireSameTree(t, tree(t, src), tree(t, target))
}

func TestKilledPrune(t *testing.T) {
	t.Parallel()

	dst := testServer(t)
	local := testLocal(t)

	if err := Create(t.Context(), dst, local, testPassword); err != nil {
		t.Fatal(err)
	}

	r := withoutShadows(openRepo(t, local))
	if err := r.SetRetention(t.Context(), Retention{Last: 2}); err != nil {
		t.Fatal(err)
	}

	src := t.TempDir()
	killed := 0

	// Kill at increasing delays to hit different stages of the cleanup.
	for i := range 8 {
		for j := range 3 {
			write(t, filepath.Join(src, fmt.Sprintf("%d.bin", j)), random(2<<20))

			if _, err := r.Backup(t.Context(), src, nil); err != nil {
				t.Fatal(err)
			}
		}

		cmd := startJob(t, "prune", local.ConfigFile)
		time.Sleep(time.Duration(300+250*i) * time.Millisecond)
		cmd.Process.Kill()

		if cmd.Wait() != nil {
			killed++
		}

		res := requireHealthy(t, local)
		if res.Snapshots < 2 {
			t.Fatalf("round %d: only %d snapshots left, want at least 2", i, res.Snapshots)
		}

		t.Logf("round %d: %d snapshots, %d bytes on the server after the kill", i, res.Snapshots, remoteBytes(t, dst))
	}

	t.Logf("%d of 8 prunes were killed before finishing", killed)

	if killed < 4 {
		t.Errorf("only %d prunes were killed midway; the test proves little", killed)
	}

	if err := startJob(t, "prune", local.ConfigFile).Wait(); err != nil {
		t.Errorf("prune after interrupted prunes: %v", err)
	}

	requireHealthy(t, local)

	list, err := r.Snapshots(t.Context())
	if err != nil || len(list) != 2 {
		t.Fatalf("%d snapshots left, %v; want 2", len(list), err)
	}

	target := filepath.Join(t.TempDir(), "restored")
	restoreTo(t, r, list[1].ID, "", target)
	requireSameTree(t, tree(t, src), tree(t, target))
}

func TestOtherComputersSnapshotsAreKept(t *testing.T) {
	t.Parallel()

	dst := testServer(t)
	r := withoutShadows(newRepo(t, dst))

	src := t.TempDir()
	for i := range 3 {
		write(t, filepath.Join(src, "a.txt"), fmt.Appendf(nil, "%d", i))

		if _, err := r.Backup(t.Context(), src, nil); err != nil {
			t.Fatal(err)
		}
	}

	if err := r.SetRetention(t.Context(), Retention{Last: 1}); err != nil {
		t.Fatal(err)
	}

	local := testLocal(t)
	if err := Connect(t.Context(), dst, local, testPassword); err != nil {
		t.Fatal(err)
	}

	if err := kopia.SetClientOptions(t.Context(), local.ConfigFile, kopia.ClientOptions{Hostname: "other-pc", Username: userName}); err != nil {
		t.Fatal(err)
	}

	other := withoutShadows(openRepo(t, local))

	res, err := other.Prune(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}

	if len(res.Expired) != 0 || !strings.HasPrefix(res.CleanupOwner, userName+"@") {
		t.Errorf("other computer's prune = %+v; want nothing expired and the owner named", res)
	}

	if l, err := other.Snapshots(t.Context()); err != nil || len(l) != 3 {
		t.Errorf("%d snapshots left, %v; want 3", len(l), err)
	}
}
