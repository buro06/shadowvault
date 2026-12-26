package repo

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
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

func TestPasswordLoginWithoutCache(t *testing.T) {
	ctx := t.Context()
	dst := passwordServer(t, "someone", "ssh-secret")
	dir := t.TempDir()
	local := Local{ConfigFile: filepath.Join(dir, "repo.config")}

	wrong := dst
	wrong.Password = "other"

	if err := wrong.Check(ctx); err == nil {
		t.Fatal("a wrong SSH password was accepted")
	}

	if err := Create(ctx, dst, local, "repo-secret"); err != nil {
		t.Fatal(err)
	}

	r, err := Open(ctx, local, "repo-secret")
	if err != nil {
		t.Fatal(err)
	}

	// The connection file holds the SSH password; what is open works without it.
	if err := os.Remove(local.ConfigFile); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Snapshots(ctx); err != nil {
		t.Fatal(err)
	}

	if err := r.Close(ctx); err != nil {
		t.Fatal(err)
	}

	left, err := os.ReadDir(dir)
	if err != nil || len(left) > 0 {
		t.Fatalf("left on disk: %v, %v", left, err)
	}
}
