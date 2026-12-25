package main

import (
	"crypto/rand"
	"errors"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shadowvault/internal/config"
	"shadowvault/internal/control"
	"shadowvault/internal/ipc"
	"shadowvault/internal/repo"
)

func call[T any](t *testing.T, method string, params any) T {
	t.Helper()

	var v T
	if err := ipc.Call(t.Context(), method, params, &v); err != nil {
		t.Fatalf("%s: %v", method, err)
	}

	return v
}

func requireRefused(t *testing.T, method string, params any, want string) {
	t.Helper()

	if err := ipc.Call(t.Context(), method, params, nil); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %v, want an error with %q", method, err, want)
	}
}

// TestControl does what the app does, against the real service: setup, browsing,
// restoring, retention, and connecting again to an existing repository.
func TestControl(t *testing.T) {
	host := os.Getenv("SHADOWVAULT_TEST_HOST")
	if host == "" {
		t.Skip("SHADOWVAULT_TEST_HOST is not set")
	}

	dir := t.TempDir()
	exe := filepath.Join(dir, "shadowvaultd.exe")
	home := filepath.Join(dir, "home")

	t.Setenv("SHADOWVAULT_HOME", home)
	t.Setenv("SHADOWVAULT_SERVICE", "ShadowVaultControlTest")

	if state, err := ipc.ServiceState(); err != nil || state != ipc.Missing {
		t.Fatalf("before installing: %q, %v", state, err)
	}

	command(t, "go", "build", "-o", exe, ".")
	t.Cleanup(func() {
		exec.Command(exe, "uninstall").Run() //nolint:errcheck

		if t.Failed() {
			log, _ := os.ReadFile(filepath.Join(home, "logs", "service.log"))
			t.Logf("service log:\n%s", log)
		}
	})
	command(t, exe, "install")

	if state, err := ipc.ServiceState(); err != nil || state != ipc.Running {
		t.Fatalf("after installing: %q, %v", state, err)
	}

	if st := call[control.Status](t, ipc.Status, nil); st.Destination != nil || st.HasPassword {
		t.Errorf("status before setup: %+v", st)
	}

	requireRefused(t, ipc.Snapshots, nil, "")

	// A key is made once, and only administrators can read it.
	key := call[control.Key](t, ipc.CreateKey, nil)
	if again := call[control.Key](t, ipc.CreateKey, nil); again != key || !strings.HasPrefix(key.Public, "ssh-ed25519 ") {
		t.Errorf("keys %+v and %+v", key, again)
	}

	if out, err := exec.Command("icacls", key.File).CombinedOutput(); err != nil || strings.Contains(string(out), `BUILTIN\Users`) || strings.Contains(string(out), "Everyone") {
		t.Errorf("permissions of the key: %v\n%s", err, out)
	}

	link := newProxy(t, net.JoinHostPort(host, "22"))
	keys := call[[]repo.HostKey](t, ipc.ScanHost, control.Host{Host: "127.0.0.1", Port: link.port})
	pinned := os.Getenv("SHADOWVAULT_TEST_HOSTKEYS")

	d := repo.SFTP{Host: "127.0.0.1", Port: link.port, User: os.Getenv("SHADOWVAULT_TEST_USER"), KeyFile: os.Getenv("SHADOWVAULT_TEST_KEY"),
		Path: path.Join(os.Getenv("SHADOWVAULT_TEST_DIR"), "run-"+rand.Text())}
	for _, k := range keys {
		if !strings.Contains(pinned, k.Key) {
			t.Errorf("unexpected host key %s", k.Key)
		}

		d.HostKeys = append(d.HostKeys, k.Key)
	}

	remoteFolder(t, d)

	// Mistakes must leave nothing behind that stops the next try.
	const password = "control-test-only"

	setup := func(change func(*control.SetupRequest)) control.SetupRequest {
		r := control.SetupRequest{Destination: d, Password: password, Create: true}
		change(&r)

		return r
	}
	requireRefused(t, ipc.Setup, setup(func(r *control.SetupRequest) { r.Destination.Path = "relative" }), "must start with /")
	requireRefused(t, ipc.Setup, setup(func(r *control.SetupRequest) { r.Destination.KeyFile = key.File }), "")
	requireRefused(t, ipc.Setup, setup(func(r *control.SetupRequest) { r.Create = false }), "")

	call[struct{}](t, ipc.Setup, setup(func(*control.SetupRequest) {}))
	requireRefused(t, ipc.Setup, setup(func(*control.SetupRequest) {}), "already connected")

	if st := call[control.Status](t, ipc.Status, nil); st.Destination == nil || st.Destination.Path != d.Path || !st.HasPassword {
		t.Errorf("status after setup: %+v", st)
	}

	src := filepath.Join(dir, "source")
	random(t, filepath.Join(src, "Zoë & co", "inner.txt"), 1234)
	random(t, filepath.Join(src, "a.txt"), 10)
	random(t, filepath.Join(src, "big.bin"), 200<<20)

	idle := func() bool { return call[control.Status](t, ipc.Status, nil).Running == nil }
	job := call[config.Job](t, ipc.SaveJob, config.Job{Name: "j", Paths: []string{src}})
	backup := func() {
		t.Helper()
		call[struct{}](t, ipc.RunJob, job.ID)
		until(t, 2*time.Minute, "the backup ends", idle)

		if s := call[control.Status](t, ipc.Status, nil).Jobs[0].State; s.Error != "" {
			t.Fatal(s.Error)
		}
	}

	backup()

	if n := len(call[[]repo.Snapshot](t, ipc.Snapshots, nil)); n != 1 {
		t.Fatalf("%d snapshots, want 1", n)
	}

	// The service has the repository open now, and must notice the next backup.
	backup()

	list := call[[]repo.Snapshot](t, ipc.Snapshots, nil)
	if len(list) != 2 {
		t.Fatalf("%d snapshots, want 2", len(list))
	}

	id := list[1].ID
	at := func(p string) control.Location { return control.Location{Snapshot: id, Path: p} }

	items := call[[]repo.Item](t, ipc.Browse, at(""))
	if len(items) != 3 || items[0].Name != "Zoë & co" || !items[0].Folder || items[0].Size != 1234 || items[1].Name != "a.txt" || items[2].Size != 200<<20 {
		t.Errorf("items: %+v", items)
	}

	if items := call[[]repo.Item](t, ipc.Browse, at("Zoë & co")); len(items) != 1 || items[0].Name != "inner.txt" || items[0].Folder {
		t.Errorf("inner items: %+v", items)
	}

	requireRefused(t, ipc.Browse, at("missing"), "missing")

	// Restore a folder.
	restored := func() control.RestoreStatus {
		t.Helper()

		var r control.RestoreStatus

		until(t, time.Minute, "the restore ends", func() bool {
			r = *call[control.Status](t, ipc.Status, nil).Restore
			return !r.Running
		})

		return r
	}
	target := filepath.Join(dir, "restored")
	call[struct{}](t, ipc.Restore, control.RestoreRequest{Location: at("Zoë & co"), Target: target})

	if r := restored(); r.Error != "" || r.ProblemCount != 0 || r.Progress.Files != 1 || r.Progress.Bytes != 1234 {
		t.Errorf("restore: %+v", r)
	}

	want, _ := os.ReadFile(filepath.Join(src, "Zoë & co", "inner.txt"))
	if got, err := os.ReadFile(filepath.Join(target, "inner.txt")); err != nil || string(got) != string(want) {
		t.Errorf("the restored file differs (%v)", err)
	}

	call[struct{}](t, ipc.Restore, control.RestoreRequest{Location: at(""), Target: target})

	if r := restored(); !strings.Contains(r.Error, "empty") {
		t.Errorf("restore into a used folder: %+v", r)
	}

	requireRefused(t, ipc.Restore, control.RestoreRequest{Location: at(""), Target: "relative"}, "choose a folder")

	// Cancel a restore in the middle.
	call[struct{}](t, ipc.Restore, control.RestoreRequest{Location: at(""), Target: filepath.Join(dir, "cancelled")})
	requireRefused(t, ipc.Restore, control.RestoreRequest{Location: at(""), Target: filepath.Join(dir, "second")}, "still running")
	requireRefused(t, ipc.Disconnect, nil, "wait for the running")
	call[struct{}](t, ipc.CancelRestore, nil)

	if r := restored(); !strings.Contains(r.Error, "cancelled") {
		t.Errorf("cancelled restore: %+v", r)
	}

	requireRefused(t, ipc.CancelRestore, nil, "no restore")

	// Retention.
	keep := repo.Retention{Last: 3, Daily: 5}
	call[struct{}](t, ipc.SetRetention, keep)

	if got := call[repo.Retention](t, ipc.Retention, nil); got != keep {
		t.Errorf("retention %+v, want %+v", got, keep)
	}

	// Disconnect, then connect to the same repository.
	call[struct{}](t, ipc.Disconnect, nil)

	if st := call[control.Status](t, ipc.Status, nil); st.Destination != nil || st.HasPassword || len(st.Jobs) != 1 {
		t.Errorf("status after disconnecting: %+v", st)
	}

	requireRefused(t, ipc.Setup, setup(func(*control.SetupRequest) {}), "already")
	requireRefused(t, ipc.Setup, setup(func(r *control.SetupRequest) { r.Create, r.Password = false, "wrong" }), "wrong repository password")
	call[struct{}](t, ipc.Setup, setup(func(r *control.SetupRequest) { r.Create = false }))

	if n := len(call[[]repo.Snapshot](t, ipc.Snapshots, nil)); n != 2 {
		t.Errorf("%d snapshots after connecting again, want 2", n)
	}

	command(t, exe, "stop")

	if state, err := ipc.ServiceState(); err != nil || state != ipc.Stopped {
		t.Errorf("after stopping: %q, %v", state, err)
	}

	if err := ipc.Call(t.Context(), ipc.Status, nil, nil); !errors.Is(err, ipc.ErrNotRunning) {
		t.Errorf("status of a stopped service: %v", err)
	}

	if log, err := os.ReadFile(filepath.Join(home, "logs", "service.log")); err != nil || strings.Contains(string(log), password) {
		t.Errorf("the log is missing or contains the password (%v)", err)
	}
}
