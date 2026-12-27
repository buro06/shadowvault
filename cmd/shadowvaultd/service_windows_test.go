package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"

	"shadowvault/internal/agent"
	"shadowvault/internal/config"
	"shadowvault/internal/ipc"
	"shadowvault/internal/repo"
)

// proxy forwards connections to the SFTP server until it is cut.
type proxy struct {
	target string
	port   int

	mu    sync.Mutex
	cut   bool
	conns []net.Conn
	sent  int64
}

func newProxy(t *testing.T, target string) *proxy {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	p := &proxy{target: target, port: l.Addr().(*net.TCPAddr).Port}
	t.Cleanup(func() { l.Close(); p.setCut(true) })

	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}

			go p.forward(in)
		}
	}()

	return p
}

func (p *proxy) forward(in net.Conn) {
	defer in.Close()

	out, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	defer out.Close()

	p.mu.Lock()
	if p.cut {
		p.mu.Unlock()
		return
	}

	p.conns = append(p.conns, in, out)
	p.mu.Unlock()

	go io.Copy(in, out)

	buf := make([]byte, 64<<10)

	for {
		n, err := in.Read(buf)
		if err != nil {
			return
		}

		p.mu.Lock()
		p.sent += int64(n)
		p.mu.Unlock()

		if _, err := out.Write(buf[:n]); err != nil {
			return
		}
	}
}

// setCut drops all connections and refuses new ones, or allows them again.
func (p *proxy) setCut(cut bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.cut = cut
	if cut {
		for _, c := range p.conns {
			c.Close()
		}

		p.conns = nil
	}
}

func (p *proxy) uploaded() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.sent
}

func command(t *testing.T, exe string, args ...string) string {
	t.Helper()

	out, err := exec.Command(exe, args...).CombinedOutput()
	t.Logf("> %s %s\n%s", filepath.Base(exe), strings.Join(args, " "), out)

	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

func status(t *testing.T) agent.Status {
	t.Helper()

	var st agent.Status
	if err := ipc.Call(t.Context(), ipc.Status, nil, &st); err != nil {
		t.Fatal(err)
	}

	return st
}

func until(t *testing.T, limit time.Duration, what string, ok func() bool) {
	t.Helper()

	for deadline := time.Now().Add(limit); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited %s in vain until %s", limit, what)
		}
	}
}

func servicePID(t *testing.T) uint32 {
	t.Helper()

	var pid uint32

	err := withService(func(s *mgr.Service) error {
		st, err := s.Query()
		pid = st.ProcessId

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	return pid
}

// TestService runs the real service through its life: installation, backups, a
// lost connection, a stop in the middle, a crash, and removal.
func TestService(t *testing.T) {
	host := os.Getenv("SHADOWVAULT_TEST_HOST")
	if host == "" {
		t.Skip("SHADOWVAULT_TEST_HOST is not set")
	}

	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	exe := filepath.Join(dir, "shadowvaultd.exe")
	cli := filepath.Join(dir, "shadowvault.exe")

	t.Setenv("SHADOWVAULT_HOME", home)
	t.Setenv("SHADOWVAULT_SERVICE", "ShadowVaultTest")
	t.Setenv("SHADOWVAULT_PASSWORD", "service-test-only")

	command(t, "go", "build", "-o", exe, ".")
	command(t, "go", "build", "-o", cli, "../shadowvault")

	link := newProxy(t, host+":22")
	dst := repo.SFTP{
		Host: "127.0.0.1", Port: link.port, User: os.Getenv("SHADOWVAULT_TEST_USER"), KeyFile: os.Getenv("SHADOWVAULT_TEST_KEY"),
		HostKeys: strings.Split(os.Getenv("SHADOWVAULT_TEST_HOSTKEYS"), ";"),
		Path:     path.Join(os.Getenv("SHADOWVAULT_TEST_DIR"), "run-"+rand.Text()),
	}
	remoteFolder(t, dst)

	local, err := config.Local()
	if err != nil {
		t.Fatal(err)
	}

	if err := repo.Create(t.Context(), dst, local, "service-test-only"); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if out, err := exec.Command(exe, "uninstall").CombinedOutput(); err == nil {
			t.Logf("removed the service in cleanup: %s", out)
		}

		if t.Failed() {
			log, _ := os.ReadFile(filepath.Join(home, "logs", "service.log"))
			t.Logf("service log:\n%s", log)
		}
	})
	command(t, exe, "install")

	small, big := filepath.Join(dir, "small"), filepath.Join(dir, "big")
	random(t, filepath.Join(small, "file.txt"), 1000)
	random(t, filepath.Join(big, "file.bin"), 300<<20)

	command(t, cli, "job", "both", "-path", small, "-path", big, "-every", "1")

	job := func() agent.JobStatus { return status(t).Jobs[0] }
	idle := func() bool { return status(t).Running == nil }

	// Without the password it must fail clearly and plan another attempt.
	command(t, cli, "run", "both")
	until(t, 20*time.Second, "the run without a password ends", func() bool { return idle() && job().State.Failures == 1 })

	if e := job().State.Error; !strings.Contains(e, "does not have the repository password") {
		t.Errorf("error = %q", e)
	}

	if err := ipc.Call(t.Context(), ipc.SetPassword, "wrong", nil); err == nil || !strings.Contains(err.Error(), "wrong repository password") {
		t.Errorf("a wrong password was stored: %v", err)
	}

	command(t, cli, "password")

	if b, err := os.ReadFile(filepath.Join(home, "password.bin")); err != nil || strings.Contains(string(b), "service-test-only") {
		t.Errorf("the stored password is missing or readable (%v)", err)
	}

	// Only the service's own account can decrypt what it stored.
	if _, err := config.Password(); err == nil {
		t.Error("an administrator could decrypt the stored password")
	}

	var saved []byte
	if err := ipc.Call(t.Context(), ipc.RecoveryFile, "wrong", &saved); err == nil || !strings.Contains(err.Error(), "wrong repository password") {
		t.Errorf("a recovery file with a wrong password: %v", err)
	}

	if err := ipc.Call(t.Context(), ipc.RecoveryFile, "service-test-only", &saved); err != nil {
		t.Error(err)
	} else if d, err := repo.ReadRecoveryFile(saved, "service-test-only"); err != nil || d.Key == "" || d.Host == "" || len(d.HostKeys) == 0 {
		t.Errorf("recovery file: %v", err)
	}

	// Cut the connection while the big file is uploading. This outage is short,
	// so the backup itself must carry on.
	before := link.uploaded()
	command(t, cli, "run", "both")
	until(t, time.Minute, "some data is sent", func() bool { return link.uploaded()-before > 40<<20 })
	link.setCut(true)
	time.Sleep(5 * time.Second)
	link.setCut(false)
	until(t, 2*time.Minute, "the backup ends", idle)

	if s := job().State; s.Error != "" || s.LastSuccess.IsZero() || s.Skipped != 0 {
		t.Fatalf("after a short outage: %+v", s)
	}

	requireRestored(t, local, small, big)

	if status(t).LastPrune.IsZero() {
		t.Error("old snapshots were not removed after the backup")
	}

	command(t, cli, "status")

	// With no connection at all, the job fails quickly and tries again later.
	link.setCut(true)
	command(t, cli, "run", "both")
	until(t, 30*time.Second, "the run without a connection ends", func() bool { return idle() && job().State.Failures == 1 })

	if wait := time.Until(job().State.RetryAt); wait < 20*time.Second || wait > time.Minute {
		t.Errorf("next attempt in %s, want about a minute", wait)
	}

	link.setCut(false)

	// Stop in the middle of a backup.
	random(t, filepath.Join(big, "file.bin"), 300<<20)
	before = link.uploaded()
	command(t, cli, "run", "both")
	until(t, time.Minute, "some data is sent", func() bool { return link.uploaded()-before > 40<<20 })

	start := time.Now()
	command(t, exe, "stop")
	t.Logf("stopped in the middle of a backup after %s", time.Since(start).Round(100*time.Millisecond))

	if err := ipc.Call(t.Context(), ipc.Status, nil, nil); !errors.Is(err, ipc.ErrNotRunning) {
		t.Errorf("status of a stopped service: %v", err)
	}

	command(t, exe, "start")

	if e := job().State.Error; !strings.Contains(e, "service stopped") {
		t.Errorf("error after the interruption = %q", e)
	}

	if !job().State.Interrupted {
		t.Error("the interrupted backup is not going to be repeated")
	}

	// Crash in the middle of a backup: Windows must start the service again.
	before = link.uploaded()
	command(t, cli, "run", "both")
	until(t, time.Minute, "some data is sent", func() bool { return link.uploaded()-before > 40<<20 })

	pid := servicePID(t)

	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		t.Fatal(err)
	}

	err = windows.TerminateProcess(h, 1)
	windows.CloseHandle(h)

	if err != nil {
		t.Fatal(err)
	}

	start = time.Now()
	until(t, time.Minute, "Windows starts the service again", func() bool {
		now := servicePID(t)
		return now != 0 && now != pid && ipc.Call(t.Context(), ipc.Status, nil, nil) == nil
	})
	t.Logf("running again %s after the crash", time.Since(start).Round(time.Second))

	command(t, cli, "run", "both")
	until(t, 2*time.Minute, "the backup ends", idle)

	if s := job().State; s.Error != "" {
		t.Fatalf("after the crash: %+v", s)
	}

	requireRestored(t, local, small, big)

	command(t, cli, "job-delete", "both")

	if out := command(t, cli, "status"); !strings.Contains(out, "No scheduled backups") {
		t.Error("the job still exists")
	}

	out, err := exec.Command("wevtutil", "qe", "Application", "/q:*[System[Provider[@Name='ShadowVaultTest']]]", "/c:1", "/rd:true", "/f:text").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "backup did not finish") {
		t.Errorf("Windows event log: %v\n%s", err, out)
	}

	command(t, exe, "uninstall")

	if err := withService(func(*mgr.Service) error { return nil }); !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		t.Errorf("after removal: %v, want no such service", err)
	}

	if log, err := os.ReadFile(filepath.Join(home, "logs", "service.log")); err != nil || strings.Contains(string(log), "service-test-only") {
		t.Errorf("the log is missing or contains the password (%v)", err)
	}
}

func random(t *testing.T, name string, size int) {
	t.Helper()

	data := make([]byte, size)
	rand.Read(data)

	if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o755), os.WriteFile(name, data, 0o644)); err != nil {
		t.Fatal(err)
	}
}

// requireRestored compares the newest snapshot of each folder with the folder.
func requireRestored(t *testing.T, local repo.Local, folders ...string) {
	t.Helper()

	r, err := repo.OpenUncached(t.Context(), local, "service-test-only")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(context.Background())

	list, err := r.Snapshots(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	for _, folder := range folders {
		id := ""

		for _, s := range list {
			if s.Source == folder {
				id = s.ID
			}
		}

		target := t.TempDir()
		if problems, err := r.Restore(t.Context(), id, "", target, nil); err != nil || len(problems) > 0 {
			t.Fatalf("restore %s: %v %v", folder, err, problems)
		}

		entries, err := os.ReadDir(folder)
		if err != nil || len(entries) == 0 {
			t.Fatal("nothing to compare", err)
		}

		for _, e := range entries {
			want, err1 := os.ReadFile(filepath.Join(folder, e.Name()))
			got, err2 := os.ReadFile(filepath.Join(target, e.Name()))

			if err := errors.Join(err1, err2); err != nil || string(got) != string(want) {
				t.Errorf("%s was not restored correctly (%v)", e.Name(), err)
			}
		}
	}
}

func remoteFolder(t *testing.T, dst repo.SFTP) {
	t.Helper()

	pem, err := os.ReadFile(dst.KeyFile)
	if err != nil {
		t.Fatal(err)
	}

	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		t.Fatal(err)
	}

	do := func(f func(*sftp.Client) error) error {
		conn, err := ssh.Dial("tcp", os.Getenv("SHADOWVAULT_TEST_HOST")+":22", &ssh.ClientConfig{
			User: dst.User,
			Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
				if !strings.Contains(strings.Join(dst.HostKeys, ";"), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))) {
					return errors.New("unexpected host key")
				}

				return nil
			},
			Timeout: 15 * time.Second,
		})
		if err != nil {
			return err
		}
		defer conn.Close()

		c, err := sftp.NewClient(conn)
		if err != nil {
			return err
		}
		defer c.Close()

		return f(c)
	}

	if err := do(func(c *sftp.Client) error { return c.MkdirAll(dst.Path) }); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := do(func(c *sftp.Client) error { return c.RemoveAll(dst.Path) }); err != nil {
			t.Errorf("clean up %s: %v", dst.Path, err)
		}
	})
}

func TestLogRotation(t *testing.T) {
	name := filepath.Join(t.TempDir(), "logs", "service.log")

	l, err := openLog(name, 1000)
	if err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.NewTextHandler(l, nil))
	for i := range 100 {
		log.Info("message", "number", i)
	}

	l.Close()

	now, err1 := os.ReadFile(name)
	old, err2 := os.ReadFile(name + ".old")

	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}

	if len(now) > 1000 || len(old) > 1000 || !strings.Contains(string(now), "number=99") {
		t.Errorf("sizes %d and %d, last lines:\n%s", len(now), len(old), now)
	}
}
