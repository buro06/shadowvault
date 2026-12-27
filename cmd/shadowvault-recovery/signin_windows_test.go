package main

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"shadowvault/internal/repo"
	"shadowvault/internal/sftptest"
)

// typing answers the questions with these lines and returns what was shown.
func typing(t *testing.T, lines []string, f func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	in, out := input, os.Stdout
	input, os.Stdout = bufio.NewReader(strings.NewReader(strings.Join(lines, "\n")+"\n")), w
	shown := make(chan string)

	go func() {
		b, _ := io.ReadAll(r) //nolint:errcheck
		shown <- string(b)
	}()

	f()

	left, _ := io.ReadAll(input) //nolint:errcheck
	input, os.Stdout = in, out
	w.Close() //nolint:errcheck
	text := <-shown

	if len(left) > 0 {
		t.Errorf("not asked for: %q", left)
	}

	return text
}

func TestMistakesWhileSigningIn(t *testing.T) {
	ctx := t.Context()
	number, key := sftptest.Serve(t, "someone", "ssh-secret")
	port := strconv.Itoa(number)
	dst := repo.SFTP{Host: "127.0.0.1", Port: number, User: "someone", Password: "ssh-secret", HostKeys: []string{key}}

	for _, dir := range []string{"/backups/laptop", "/backups/office"} {
		dst.Path = dir
		if err := repo.Create(ctx, dst, repo.Local{ConfigFile: filepath.Join(t.TempDir(), "c")}, "repo-secret"); err != nil {
			t.Fatal(err)
		}
	}

	var (
		in  signIn
		r   *repo.Repo
		err error
	)

	text := typing(t, []string{
		"3", "2", // no such choice
		"", "no-such-server.invalid", port, // not found: asked again
		"127.0.0.1", "99999", "", // no such port, then the kept one
		"no", "", "", "yes", // not my server, then kept answers
		"somone", "ssh-secret", // wrong user
		"someone", "wrong", // wrong password
		"", "<", // back from the password to the user
		"", "", "C:\\no-such-key", "<", // a key file after all, then not
		"ssh-secret",
		"/bakcups", "1", // misspelled folder, then opened from the list
		"9", "U", "backups", "2", // no such entry, up, by name
		"wrong", "<", // wrong password, then the other folder
		"laptop", "", "wrong", "repo-secret",
	}, func() { r, err = in.open(ctx) })
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}

	r.Close(ctx) //nolint:errcheck

	if in.dst.Path != "/backups/laptop" || in.dst.User != "someone" {
		t.Errorf("signed in to %+v", in.dst)
	}

	if n := strings.Count(text, "identifies itself"); n != 2 {
		t.Errorf("asked %d times about the server's keys, want 2", n)
	}

	// Without images the user is back at the folders, still signed in.
	text = typing(t, []string{"2", "repo-secret"}, func() { r, err = in.open(ctx) })
	if err != nil || in.dst.Path != "/backups/office" {
		t.Fatalf("second repository: %v, %s\n%s", err, in.dst.Path, text)
	}

	r.Close(ctx) //nolint:errcheck
}

func TestMistakesWithRecoveryFile(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	number, key := sftptest.Serve(t, "someone", "ssh-secret")
	dst := repo.SFTP{Host: "127.0.0.1", Port: number, User: "someone", HostKeys: []string{key}, Path: "/r", KeyFile: filepath.Join(dir, "id")}

	if _, err := repo.CreateKey(dst.KeyFile); err != nil {
		t.Fatal(err)
	}

	data, err := repo.NewRecoveryFile(dst, "repo-secret")
	if err != nil {
		t.Fatal(err)
	}

	good, bad := filepath.Join(dir, "pc.shadowvault"), filepath.Join(dir, "bad.shadowvault")
	if err := os.WriteFile(good, data, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(bad, data[:len(data)/2], 0o600); err != nil {
		t.Fatal(err)
	}

	// The server takes no keys, so it ends with going back and then stopping.
	text := typing(t, []string{
		"1", filepath.Join(dir, "missing"), bad, "repo-secret",
		`"` + good + `"`, "", "wrong", "repo-secret",
		"no", "<",
	}, func() { _, err = new(signIn).open(ctx) })
	if err != errQuit { //nolint:errorlint // exactly this
		t.Errorf("%v, want the end of the input", err)
	}

	for _, want := range []string{"damaged", "not the password of this file", "no longer accepted"} {
		if !strings.Contains(text, want) {
			t.Errorf("not shown: %q in\n%s", want, text)
		}
	}
}

func TestDiskAnswer(t *testing.T) {
	for s, want := range map[string]struct {
		n     int
		force bool
		ok    bool
	}{
		"1": {1, false, true}, "force 0": {0, true, true}, " FORCE  2 ": {2, true, true},
		"": {}, "force": {}, "-1": {}, "1 2": {}, "erase 1": {}, "force 1 2": {},
	} {
		n, force, err := diskAnswer(s)
		if n != want.n || force != want.force || (err == nil) != want.ok {
			t.Errorf("%q: %d, %v, %v", s, n, force, err)
		}
	}
}
