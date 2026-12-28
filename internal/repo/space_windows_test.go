package repo

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"shadowvault/internal/sftptest"
	"shadowvault/internal/vss"
)

func TestServerSpace(t *testing.T) {
	const gb = 1 << 30 / 512 // blocks

	var disk sftptest.Disk

	disk.Free.Store(400 * gb)
	disk.Total.Store(1000 * gb)

	ctx := t.Context()
	port, key := sftptest.ServeDisk(t, "someone", "ssh-secret", &disk)
	dst := SFTP{Host: "127.0.0.1", Port: port, User: "someone", Password: "ssh-secret", Path: "/repository", HostKeys: []string{key}}
	r := newRepo(t, dst)

	// Without a shadow copy the backup reads the files directly.
	onShadow := func() {}
	r.shadow = func(context.Context, string) (shadowCopy, error) {
		onShadow()
		return shadowCopy{}, vss.ErrUnsupported
	}

	usage := func() Usage {
		t.Helper()

		u, err := dst.Usage(ctx)
		if err != nil {
			t.Fatal(err)
		}

		if want := remoteBytes(t, dst); u.Stored != want {
			t.Errorf("stored %d, want %d", u.Stored, want)
		}

		return u
	}

	before := usage()
	if before.Free != 400<<30 || before.Total != 1000<<30 || before.Low {
		t.Errorf("usage %+v", before)
	}

	dir := t.TempDir()
	write(t, filepath.Join(dir, "a"), random(3<<20))

	if _, err := r.Backup(ctx, dir, nil); err != nil {
		t.Fatal(err)
	}

	after := usage()
	if after.Stored < before.Stored+3<<20 {
		t.Errorf("stored %d after a 3 MB backup, %d before", after.Stored, before.Stored)
	}

	disk.Free.Store(40 * gb)

	if !usage().Low {
		t.Error("no warning with 40 of 1000 GB free")
	}

	// Too little from the start: nothing is uploaded.
	disk.Free.Store(gb / 2)
	write(t, filepath.Join(dir, "b"), random(3<<20))

	if _, err := r.Backup(ctx, dir, nil); !errors.Is(err, ErrNoSpace) {
		t.Errorf("backup to a full server: %v", err)
	}

	if u := usage(); u.Stored != after.Stored {
		t.Errorf("stored %d, was %d", u.Stored, after.Stored)
	}

	// Full in the middle of a backup.
	disk.Free.Store(400 * gb)

	onShadow = func() { disk.Free.Store(0) }

	if _, err := r.Backup(ctx, dir, nil); !errors.Is(err, ErrNoSpace) {
		t.Errorf("the server filled up: %v", err)
	}

	disk.Free.Store(400 * gb)

	onShadow = func() {}

	if _, err := r.Backup(ctx, dir, nil); err != nil {
		t.Errorf("with space again: %v", err)
	}

	if s, err := r.Snapshots(ctx); err != nil || len(s) != 2 {
		t.Errorf("%d snapshots, want 2 (%v)", len(s), err)
	}
}

func TestSpaceUnknown(t *testing.T) {
	if s := (Space{}); s.full() || s.low() {
		t.Error("a server that does not tell its space counts as full")
	}
}
