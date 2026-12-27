// Package sftptest is an SFTP server in memory for tests.
package sftptest

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Serve starts a server on 127.0.0.1 that takes only this user and password. It
// returns the port and the host key.
func Serve(t *testing.T, user, password string) (port int, hostKey string) {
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

			go serve(c, cfg, files)
		}
	}()

	return l.Addr().(*net.TCPAddr).Port, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
}

func serve(c net.Conn, cfg *ssh.ServerConfig, files sftp.Handlers) {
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
}
