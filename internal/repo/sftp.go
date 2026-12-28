package repo

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	kopia "github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob/sftp"
	pkgsftp "github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const dialTimeout = 15 * time.Second

// ErrHostKeyMismatch means the server did not present the pinned host key.
var ErrHostKeyMismatch = errors.New("server's SSH host key does not match any pinned key")

// SFTP is a repository destination.
type SFTP struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	User    string `json:"user"`
	KeyFile string `json:"keyFile"` // absolute path to a private key
	Path    string `json:"path"`    // absolute path on the server
	// Password logs in without a key, and Key is a private key itself, used in
	// place of KeyFile. Both are meant for recovery, with OpenOnce: Connect would
	// write them into the connection file.
	Password string `json:"-"`
	Key      string `json:"-"`
	// HostKeys pins the server, each in authorized_keys form: "ssh-ed25519 AAAA...".
	// List every key the server has: Kopia lets the server and client negotiate
	// the key type, so pinning just one type can reject the genuine server.
	HostKeys []string `json:"hostKeys"`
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
		Password:       s.Password,
		KeyData:        s.Key,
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

	auth := ssh.Password(s.Password)

	if s.Password == "" {
		pem := []byte(s.Key)

		if s.Key == "" {
			var err error
			if pem, err = os.ReadFile(s.KeyFile); err != nil {
				return nil, fmt.Errorf("SSH key: %w", err)
			}
		}

		signer, err := ssh.ParsePrivateKey(pem)
		if err != nil {
			return nil, fmt.Errorf("SSH key: %w", err)
		}

		auth = ssh.PublicKeys(signer)
	}

	return &ssh.ClientConfig{
		User: s.User,
		Auth: []ssh.AuthMethod{auth},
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

// ErrLogin means that the server refused the user name, password or key.
var ErrLogin = errors.New("the server refused this sign-in")

// dial logs in. The connection ends after the time limit at the latest.
func (s SFTP) dial(ctx context.Context, limit time.Duration) (*ssh.Client, error) {
	cfg, err := s.clientConfig()
	if err != nil {
		return nil, err
	}

	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", s.addr())
	if err != nil {
		return nil, err
	}

	if err := conn.SetDeadline(time.Now().Add(limit)); err != nil {
		return nil, errors.Join(err, conn.Close())
	}

	c, channels, requests, err := ssh.NewClientConn(conn, s.addr(), cfg)
	if err != nil {
		conn.Close() //nolint:errcheck

		// The library has no error value for this.
		if strings.Contains(err.Error(), "unable to authenticate") {
			err = fmt.Errorf("%w: %w", ErrLogin, err)
		}

		return nil, fmt.Errorf("SSH login to %s: %w", s.addr(), err)
	}

	return ssh.NewClient(c, channels, requests), nil
}

// Check logs in once to confirm the pinned host keys and the credentials.
func (s SFTP) Check(ctx context.Context) error {
	c, err := s.dial(ctx, dialTimeout)
	if err != nil {
		return err
	}

	return c.Close()
}

// Folder is a folder on the server.
type Folder struct {
	Name       string
	Repository bool // holds a repository
}

// Listing is what a folder on the server holds, without hidden folders.
type Listing struct {
	Path       string
	Repository bool
	Folders    []Folder
}

// Browse lists a folder on the server; "" is the one that the user starts in.
func (s SFTP) Browse(ctx context.Context, dir string) (l Listing, err error) {
	conn, err := s.dial(ctx, time.Minute)
	if err != nil {
		return l, err
	}
	defer conn.Close() //nolint:errcheck

	c, err := pkgsftp.NewClient(conn)
	if err != nil {
		return l, err
	}
	defer c.Close() //nolint:errcheck

	if dir == "" {
		dir = "."
	}

	if l.Path, err = c.RealPath(dir); err != nil {
		return l, err
	}

	holds := func(dir string) bool {
		_, err := c.Stat(path.Join(dir, "kopia.repository.f"))
		return err == nil
	}

	if l.Repository = holds(l.Path); l.Repository {
		return l, nil
	}

	entries, err := c.ReadDir(l.Path)
	if err != nil {
		return l, err
	}

	for _, e := range entries {
		full := path.Join(l.Path, e.Name())

		// Links to folders count too.
		if e.Mode()&os.ModeSymlink != 0 {
			if e, err = c.Stat(full); err != nil {
				continue
			}
		}

		if e.IsDir() && !strings.HasPrefix(path.Base(full), ".") {
			l.Folders = append(l.Folders, Folder{Name: path.Base(full), Repository: holds(full)})
		}
	}

	slices.SortFunc(l.Folders, func(a, b Folder) int { return strings.Compare(a.Name, b.Name) })

	return l, nil
}

// HostKey is one of a server's SSH host keys.
type HostKey struct {
	Key         string `json:"key"`         // authorized_keys form, for SFTP.HostKeys
	Fingerprint string `json:"fingerprint"` // "SHA256:..."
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

// Destination returns the server this machine was connected to.
func Destination(local Local) (SFTP, error) {
	cfg, err := kopia.LoadConfigFromFile(local.ConfigFile)
	if err != nil {
		return SFTP{}, err
	}

	if cfg.Storage == nil {
		return SFTP{}, errors.New("the connection file has no destination")
	}

	o, ok := cfg.Storage.Config.(*sftp.Options)
	if !ok {
		return SFTP{}, errors.New("the destination is not an SFTP server")
	}

	return fromOptions(o), nil
}

// fromOptions is the reverse of options.
func fromOptions(o *sftp.Options) SFTP {
	dst := SFTP{Host: o.Host, Port: o.Port, User: o.Username, KeyFile: o.Keyfile, Path: o.Path, Password: o.Password, Key: o.KeyData}

	for line := range strings.Lines(o.KnownHostsData) {
		if _, key, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			dst.HostKeys = append(dst.HostKeys, key)
		}
	}

	return dst
}

// CheckDestination logs in to the server this machine was connected to. Opening
// the repository retries for minutes before reporting that a server is
// unreachable; this says so at once.
func CheckDestination(ctx context.Context, local Local) error {
	dst, err := Destination(local)
	if err != nil {
		return err
	}

	return dst.Check(ctx)
}

// ErrPassphrase means that a private key needs its passphrase, or another one.
var ErrPassphrase = errors.New("the SSH key is protected by a passphrase")

// LoadKey reads a private key file for SFTP.Key.
func LoadKey(file, passphrase string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}

	missing := (*ssh.PassphraseMissingError)(nil)

	_, err = ssh.ParseRawPrivateKey(data)
	if err == nil {
		return string(data), nil
	}

	if !errors.As(err, &missing) {
		return "", fmt.Errorf("%s is not a private SSH key: %w", file, err)
	}

	if passphrase == "" {
		return "", ErrPassphrase
	}

	key, err := ssh.ParseRawPrivateKeyWithPassphrase(data, []byte(passphrase))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPassphrase, err)
	}

	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		return "", err
	}

	return string(pem.EncodeToMemory(block)), nil
}

// CreateKey makes a new SSH key pair in file, unless it exists, and returns the
// line to add to the server's authorized_keys.
func CreateKey(file string) (string, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return "", err
		}

		block, err := ssh.MarshalPrivateKey(private, "shadowvault")
		if err != nil {
			return "", err
		}

		data = pem.EncodeToMemory(block)
		if err := os.WriteFile(file, data, 0o600); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}

	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return "", fmt.Errorf("SSH key %s: %w", file, err)
	}

	host, _ := os.Hostname() //nolint:errcheck // only a comment

	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " shadowvault@" + strings.ToLower(host), nil
}
