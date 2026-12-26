package main

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/windows"

	"shadowvault/internal/repo"
)

// TestCommands runs the real program through a whole backup cycle.
func TestCommands(t *testing.T) {
	host := os.Getenv("SHADOWVAULT_TEST_HOST")
	if host == "" {
		t.Skip("SHADOWVAULT_TEST_HOST is not set")
	}

	dir := t.TempDir()
	exe := filepath.Join(dir, "shadowvault.exe")

	if out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	env := append(os.Environ(), "SHADOWVAULT_HOME="+filepath.Join(dir, "home"), "SHADOWVAULT_PASSWORD=cli-test-only")

	sv := func(wantExit int, wantOutput string, args ...string) string {
		t.Helper()

		cmd := exec.Command(exe, args...)
		cmd.Env = env

		out, err := cmd.CombinedOutput()

		code := 0
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}

		t.Logf("> shadowvault %s  (exit %d)\n%s", strings.Join(args, " "), code, out)

		if code != wantExit || !strings.Contains(string(out), wantOutput) {
			t.Fatalf("want exit %d and output containing %q", wantExit, wantOutput)
		}

		return string(out)
	}

	remote := path.Join(os.Getenv("SHADOWVAULT_TEST_DIR"), "run-"+rand.Text())
	server := []string{
		"-host", host, "-user", os.Getenv("SHADOWVAULT_TEST_USER"),
		"-key", os.Getenv("SHADOWVAULT_TEST_KEY"), "-path", remote,
	}

	t.Cleanup(func() { removeRemote(t, host, remote) })

	sv(1, "no repository is set up", "snapshots")
	sv(2, "unknown command", "nonsense")

	out := sv(1, "pass them with -accept-host-keys", append([]string{"init"}, server...)...)
	sv(1, "not among the accepted", append([]string{"init", "-accept-host-keys", "SHA256:wrong"}, server...)...)

	var prints []string

	for _, f := range strings.Fields(out) {
		if strings.HasPrefix(f, "SHA256:") {
			prints = append(prints, f)
		}
	}

	accept := []string{"-accept-host-keys", strings.Join(prints, ",")}
	sv(0, "WRITE DOWN", append(append([]string{"init"}, accept...), server...)...)
	sv(1, "already set up", append(append([]string{"init"}, accept...), server...)...)

	src := filepath.Join(dir, "source")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(src, "sub", "hello.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	id := strings.TrimSuffix(strings.Fields(sv(0, "1 files", "backup", src))[1], ":")

	if err := os.WriteFile(filepath.Join(src, "second.txt"), []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}

	sv(0, "2 files", "backup", src, "-quiet")
	sv(0, id, "snapshots")

	target := filepath.Join(dir, "restored")
	sv(0, "Restored", "restore", id, target, "-path", `sub\hello.txt`)

	if b, err := os.ReadFile(filepath.Join(target, "hello.txt")); err != nil || string(b) != "hello" {
		t.Errorf("restored file = %q, %v", b, err)
	}

	sv(1, "must be empty", "restore", id, target)

	sv(0, "last 10, hourly 48", "retention")
	sv(0, "last 1, hourly 0, daily 0, weekly 0, monthly 0, yearly 0", "retention",
		"-last", "1", "-hourly", "0", "-daily", "0", "-weekly", "0", "-monthly", "0", "-yearly", "0")
	sv(1, "at least one", "retention", "-last", "0")
	sv(0, "Would delete 1", "prune", "-dry-run")
	sv(0, "Deleted 1", "prune")
	sv(0, "No problems found", "verify", "-full")

	saved := filepath.Join(dir, "pc.shadowvault")
	sv(0, "Saved", "recovery-file", saved)
	sv(1, "exists", "recovery-file", saved)

	data, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}

	dst, err := repo.ReadRecoveryFile(data, "cli-test-only")
	if err != nil {
		t.Fatal(err)
	}

	if r, err := repo.OpenOnce(t.Context(), dst, "cli-test-only"); err != nil {
		t.Errorf("open the repository with the recovery file: %v", err)
	} else {
		r.Close(t.Context()) //nolint:errcheck
	}

	if err := os.WriteFile(filepath.Join(src, "second.txt"), []byte("changed since the last backup"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Hold the file open for writing without sharing it. An unshared read-only
	// handle was seen not to keep other readers out.
	name, err := windows.UTF16PtrFromString(filepath.Join(src, "second.txt"))
	if err != nil {
		t.Fatal(err)
	}

	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	sv(0, "2 files", "backup", src) // read from a shadow copy
	windows.CloseHandle(h)

	makeUnsupported(t, filepath.Join(src, "second.txt"))
	sv(3, "second.txt: ", "backup", src)
	sv(0, "[1 skipped]", "snapshots")
	sv(0, "second.txt: ", "snapshots", "-skipped")

	sd, err := windows.GetNamedSecurityInfo(filepath.Join(dir, "home"), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}

	if got, want := sd.String(), "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"; strings.Replace(got, "D:PAI", "D:P", 1) != want {
		t.Errorf("settings folder permissions = %s, want %s", got, want)
	}

	env = append(env, "SHADOWVAULT_PASSWORD=wrong")
	sv(1, "wrong repository password", "snapshots")
}

// makeUnsupported marks a file as belonging to an unknown storage driver, which
// backups cannot save.
func makeUnsupported(t *testing.T, name string) {
	t.Helper()

	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}

	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)

	// REPARSE_GUID_DATA_BUFFER: tag, data length, reserved, owner's GUID, data.
	buf := make([]byte, 28)
	binary.LittleEndian.PutUint32(buf, 0x123)
	binary.LittleEndian.PutUint16(buf[4:], 4)
	rand.Read(buf[8:24])

	var n uint32
	if err := windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &buf[0], uint32(len(buf)), nil, 0, &n, nil); err != nil {
		t.Fatal(err)
	}
}

func removeRemote(t *testing.T, host, dir string) {
	t.Helper()

	pem, err := os.ReadFile(os.Getenv("SHADOWVAULT_TEST_KEY"))
	if err != nil {
		t.Fatal(err)
	}

	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		t.Fatal(err)
	}

	conn, err := ssh.Dial("tcp", host+":22", &ssh.ClientConfig{
		User: os.Getenv("SHADOWVAULT_TEST_USER"),
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if !strings.Contains(os.Getenv("SHADOWVAULT_TEST_HOSTKEYS"), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))) {
				return errors.New("unexpected host key")
			}

			return nil
		},
		Timeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	client, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if err := client.RemoveAll(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("clean up %s: %v", dir, err)
	}
}
