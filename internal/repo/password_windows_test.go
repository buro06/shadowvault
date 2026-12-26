package repo

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// passwordServer is an SFTP server in memory that takes only a password.
func passwordServer(t *testing.T, user, password string) SFTP {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if c.User() == user && string(p) == password {
			return nil, nil
		}

		return nil, errors.New("denied")
	}}
	cfg.AddHostKey(signer)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { l.Close() }) //nolint:errcheck

	files := sftp.InMemHandler()

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			go func() {
				_, channels, requests, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}

				go ssh.DiscardRequests(requests)

				for ch := range channels {
					ch, requests, err := ch.Accept()
					if err != nil {
						return
					}

					go func() {
						for r := range requests {
							r.Reply(r.Type == "subsystem", nil) //nolint:errcheck
						}
					}()
					go func() {
						sftp.NewRequestServer(ch, files).Serve() //nolint:errcheck
						ch.Close()                               //nolint:errcheck // clients wait for this
					}()
				}
			}()
		}
	}()

	return SFTP{
		Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, User: user, Password: password, Path: "/repository",
		HostKeys: []string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))},
	}
}

func TestOpenOnce(t *testing.T) {
	ctx := t.Context()
	dst := passwordServer(t, "someone", "ssh-secret")
	local := Local{ConfigFile: filepath.Join(t.TempDir(), "repo.config")}

	temp := t.TempDir()
	t.Setenv("TMP", temp)

	wrong := dst
	wrong.Password = "other"

	if err := wrong.Check(ctx); err == nil {
		t.Fatal("a wrong SSH password was accepted")
	}

	if err := Create(ctx, dst, local, "repo-secret"); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenOnce(ctx, dst, "other"); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("wrong repository password: %v", err)
	}

	r, err := OpenOnce(ctx, dst, "repo-secret")
	if err != nil {
		t.Fatal(err)
	}

	left, err := os.ReadDir(temp)
	if err != nil || len(left) > 0 {
		t.Errorf("left on disk while open: %v, %v", left, err)
	}

	if _, err := r.Snapshots(ctx); err != nil {
		t.Error(err)
	}

	if err := r.Close(ctx); err != nil {
		t.Error(err)
	}
}

func TestRecoveryFile(t *testing.T) {
	dst := passwordServer(t, "backup-user", "unused")
	dst.Password = ""
	dst.KeyFile = filepath.Join(t.TempDir(), "id")

	if _, err := CreateKey(dst.KeyFile); err != nil {
		t.Fatal(err)
	}

	key, err := os.ReadFile(dst.KeyFile)
	if err != nil {
		t.Fatal(err)
	}

	data, err := NewRecoveryFile(dst, "repo-secret")
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range []string{"repo-secret", dst.Host, dst.User, dst.Path, "PRIVATE KEY"} {
		if strings.Contains(string(data), s) {
			t.Errorf("the file shows %q", s)
		}
	}

	got, err := ReadRecoveryFile(data, "repo-secret")
	if err != nil {
		t.Fatal(err)
	}

	want := dst
	want.KeyFile, want.Key = "", string(key)

	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}

	if _, err := got.clientConfig(); err != nil {
		t.Errorf("the key cannot be used: %v", err)
	}

	if _, err := ReadRecoveryFile(data, "other"); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("wrong password: %v", err)
	}

	for i := 0; i < len(data); i += 7 {
		bad := bytes.Clone(data)
		bad[i] ^= 1

		if d, err := ReadRecoveryFile(bad, "repo-secret"); err == nil && !reflect.DeepEqual(d, want) {
			t.Fatalf("damage at byte %d gave a different destination", i)
		}
	}

	for _, bad := range [][]byte{nil, data[:len(data)/2], []byte("{}"), []byte("hello")} {
		if _, err := ReadRecoveryFile(bad, "repo-secret"); !errors.Is(err, ErrDamagedFile) {
			t.Errorf("damaged file: %v", err)
		}
	}
}

func TestLoadKey(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	block, err := ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte("phrase"))
	if err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(t.TempDir(), "id")
	write(t, file, pem.EncodeToMemory(block))

	for _, wrong := range []string{"", "other"} {
		if _, err := LoadKey(file, wrong); !errors.Is(err, ErrPassphrase) {
			t.Errorf("passphrase %q: %v", wrong, err)
		}
	}

	key, err := LoadKey(file, "phrase")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ssh.ParsePrivateKey([]byte(key)); err != nil {
		t.Error(err)
	}

	write(t, file, []byte("not a key"))

	if _, err := LoadKey(file, ""); err == nil || errors.Is(err, ErrPassphrase) {
		t.Errorf("not a key: %v", err)
	}
}
