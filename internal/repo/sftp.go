package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kopia/kopia/repo/blob/sftp"
	"golang.org/x/crypto/ssh"
)

const dialTimeout = 15 * time.Second

// ErrHostKeyMismatch means the server did not present the pinned host key.
var ErrHostKeyMismatch = errors.New("server's SSH host key does not match any pinned key")

// SFTP is a repository destination.
type SFTP struct {
	Host    string
	Port    int
	User    string
	KeyFile string // absolute path to a private key
	Path    string // absolute path on the server
	// HostKeys pins the server, each in authorized_keys form: "ssh-ed25519 AAAA...".
	// List every key the server has: Kopia lets the server and client negotiate
	// the key type, so pinning just one type can reject the genuine server.
	HostKeys []string
}

func (s SFTP) addr() string {
	return net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
}

func (s SFTP) options() *sftp.Options {
	host := s.Host
	if s.Port != 22 {
		host = fmt.Sprintf("[%s]:%d", s.Host, s.Port)
	}

	var known strings.Builder
	for _, k := range s.HostKeys {
		known.WriteString(host + " " + strings.TrimSpace(k) + "\n")
	}

	return &sftp.Options{
		Host:           s.Host,
		Port:           s.Port,
		Username:       s.User,
		Keyfile:        s.KeyFile,
		Path:           s.Path,
		KnownHostsData: known.String(),
	}
}

// clientConfig negotiates host keys the way Kopia does, by leaving
// HostKeyAlgorithms unset, so Check and Kopia agree about a server.
func (s SFTP) clientConfig() (*ssh.ClientConfig, error) {
	if len(s.HostKeys) == 0 {
		return nil, errors.New("no pinned host key")
	}

	var pinned [][]byte

	for _, k := range s.HostKeys {
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(k))
		if err != nil {
			return nil, fmt.Errorf("pinned host key: %w", err)
		}

		pinned = append(pinned, key.Marshal())
	}

	pem, err := os.ReadFile(s.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("SSH key: %w", err)
	}

	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		return nil, fmt.Errorf("SSH key: %w", err)
	}

	return &ssh.ClientConfig{
		User: s.User,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			for _, p := range pinned {
				if bytes.Equal(p, key.Marshal()) {
					return nil
				}
			}

			return ErrHostKeyMismatch
		},
	}, nil
}

// Check logs in once to confirm the pinned host keys and the credentials.
func (s SFTP) Check(ctx context.Context) error {
	cfg, err := s.clientConfig()
	if err != nil {
		return err
	}

	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", s.addr())
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck

	if err := conn.SetDeadline(time.Now().Add(dialTimeout)); err != nil {
		return err
	}

	c, _, _, err := ssh.NewClientConn(conn, s.addr(), cfg)
	if err != nil {
		return fmt.Errorf("SSH login to %s: %w", s.addr(), err)
	}

	return c.Close()
}

// HostKey is one of a server's SSH host keys.
type HostKey struct {
	Key         string // authorized_keys form, for SFTP.HostKeys
	Fingerprint string // "SHA256:..."
}

// errGotKey stops a handshake once the host key is known.
var errGotKey = errors.New("host key received")

// ScanHostKeys fetches a server's host keys without logging in. The caller must
// have the user confirm them before they are trusted.
func ScanHostKeys(ctx context.Context, host string, port int) ([]HostKey, error) {
	var (
		keys    []HostKey
		lastErr error
	)

	addr := SFTP{Host: host, Port: port}.addr()

	for _, algorithms := range [][]string{
		{ssh.KeyAlgoED25519},
		{ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521},
		{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256},
	} {
		conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}

		if err := conn.SetDeadline(time.Now().Add(dialTimeout)); err != nil {
			return nil, errors.Join(err, conn.Close())
		}

		_, _, _, err = ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
			HostKeyAlgorithms: algorithms,
			HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
				keys = append(keys, HostKey{
					Key:         strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))),
					Fingerprint: ssh.FingerprintSHA256(key),
				})

				return errGotKey
			},
		})
		conn.Close() //nolint:errcheck

		// A server without this type of key fails here, which is expected.
		if !errors.Is(err, errGotKey) {
			lastErr = err
		}
	}

	if len(keys) == 0 {
		return nil, fmt.Errorf("read host keys of %s: %w", addr, lastErr)
	}

	return keys, nil
}
