package repo

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"golang.org/x/crypto/argon2"
)

// RecoveryExt is the extension of recovery files.
const RecoveryExt = ".shadowvault"

// ErrDamagedFile means that a recovery file is incomplete or was changed.
var ErrDamagedFile = errors.New("this is not a recovery file, or it is damaged")

// recoveryFile holds what is needed to reach a repository, encrypted with a key
// that is made from the repository password. The names are a file format.
type recoveryFile struct {
	Version  int    `json:"shadowvaultRecoveryFile"`
	Time     uint32 `json:"argon2idTime"`
	Memory   uint32 `json:"argon2idMemoryKiB"`
	Threads  uint8  `json:"argon2idThreads"`
	Salt     []byte `json:"salt"`
	Nonce    []byte `json:"nonce"`
	Data     []byte `json:"data"`
	Checksum []byte `json:"checksum"` // tells damage from a wrong password
}

// recoveryData is the encrypted part.
type recoveryData struct {
	Server SFTP   `json:"server"`
	Key    string `json:"key"`
}

const (
	recoveryVersion = 1
	maxRecoveryFile = 1 << 20
	maxKDFMemory    = 1 << 20 // KiB
	maxKDFTime      = 20
)

func (f *recoveryFile) cipher(password string) (cipher.AEAD, error) {
	block, err := aes.NewCipher(argon2.IDKey([]byte(password), f.Salt, f.Time, f.Memory, f.Threads, 32))
	if err != nil {
		return nil, err
	}

	return cipher.NewGCM(block)
}

func (f *recoveryFile) sum() []byte {
	h := sha256.New()
	fmt.Fprintf(h, "%d %d %d %d %x %x %x", f.Version, f.Time, f.Memory, f.Threads, f.Salt, f.Nonce, f.Data)

	return h.Sum(nil)
}

// NewRecoveryFile returns the contents of a recovery file for a destination that
// uses an SSH key. It does not hold the repository password, and the caller must
// have checked that the password is right: with any other one, the file could be
// opened but the repository could not.
func NewRecoveryFile(dst SFTP, password string) ([]byte, error) {
	if password == "" {
		return nil, errors.New("repository password must not be empty")
	}

	key := dst.Key
	if key == "" {
		data, err := os.ReadFile(dst.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("SSH key: %w", err)
		}

		key = string(data)
	}

	dst.KeyFile = "" // means nothing on another computer

	plain, err := json.Marshal(recoveryData{dst, key})
	if err != nil {
		return nil, err
	}

	f := recoveryFile{Version: recoveryVersion, Time: 3, Memory: 256 << 10, Threads: 4, Salt: make([]byte, 16), Nonce: make([]byte, 12)}
	rand.Read(f.Salt)  //nolint:errcheck // never fails
	rand.Read(f.Nonce) //nolint:errcheck

	c, err := f.cipher(password)
	if err != nil {
		return nil, err
	}

	f.Data = c.Seal(nil, f.Nonce, plain, nil)
	f.Checksum = f.sum()

	return json.MarshalIndent(f, "", "  ")
}

// ReadRecoveryFile returns the destination that a recovery file describes.
func ReadRecoveryFile(data []byte, password string) (SFTP, error) {
	var f recoveryFile
	if len(data) > maxRecoveryFile || json.Unmarshal(data, &f) != nil || f.Version == 0 {
		return SFTP{}, ErrDamagedFile
	}

	if f.Version != recoveryVersion {
		return SFTP{}, errors.New("this recovery file was made by a newer version of ShadowVault")
	}

	if !bytes.Equal(f.Checksum, f.sum()) || len(f.Nonce) != 12 ||
		f.Time < 1 || f.Time > maxKDFTime || f.Memory > maxKDFMemory || f.Threads < 1 {
		return SFTP{}, ErrDamagedFile
	}

	c, err := f.cipher(password)
	if err != nil {
		return SFTP{}, err
	}

	plain, err := c.Open(nil, f.Nonce, f.Data, nil)
	if err != nil {
		return SFTP{}, ErrWrongPassword
	}

	var d recoveryData
	if err := json.Unmarshal(plain, &d); err != nil {
		return SFTP{}, ErrDamagedFile
	}

	d.Server.Key = d.Key

	return d.Server, nil
}
