package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"

	"shadowvault/internal/image"
	"shadowvault/internal/schedule"
)

// Job is a set of files and folders that are backed up together. One of the
// paths can be image.System.
type Job struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Paths    []string          `json:"paths"`
	Schedule schedule.Schedule `json:"schedule"`
}

// Validate reports whether the job can be saved.
func (j Job) Validate() error {
	if strings.TrimSpace(j.Name) == "" {
		return errors.New("the job needs a name")
	}

	if len(j.Paths) == 0 {
		return errors.New("the job needs at least one file or folder")
	}

	for _, p := range j.Paths {
		// The service's own current folder means nothing to the user.
		if p != image.System && !filepath.IsAbs(p) {
			return fmt.Errorf("%s is not a full path", p)
		}
	}

	return j.Schedule.Validate()
}

// ServiceName is the name of the Windows service and of its control pipe. Tests
// change it so as not to touch an installed service.
func ServiceName() string {
	if n := os.Getenv("SHADOWVAULT_SERVICE"); n != "" {
		return n
	}

	return "ShadowVault"
}

// ReadFile loads a JSON file from the settings folder. A missing file leaves v
// unchanged.
func ReadFile(name string, v any) error {
	d, err := Dir()
	if err != nil {
		return err
	}

	data, err := os.ReadFile(filepath.Join(d, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s is damaged: %w", filepath.Join(d, name), err)
	}

	return nil
}

// WriteFile saves v as a JSON file in the settings folder.
func WriteFile(name string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}

	return replace(name, data)
}

// replace writes a file so that a crash leaves either the old or the new one.
func replace(name string, data []byte) error {
	d, err := Dir()
	if err != nil {
		return err
	}

	f, err := os.CreateTemp(d, name+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) //nolint:errcheck // gone if all went well

	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}

	return os.Rename(f.Name(), filepath.Join(d, name))
}

const passwordFile = "password.bin"

// ErrNoPassword means the service has not been given the repository password.
var ErrNoPassword = errors.New("the service does not have the repository password; run \"shadowvault password\" as administrator")

// SavePassword stores the repository password, encrypted by Windows for the
// account this runs as. Called by the service, that is LocalSystem, so other
// accounts cannot decrypt it even if they get hold of the file.
func SavePassword(password string) error {
	in := []byte(password)

	out, err := dpapi(in, func(in, out *windows.DataBlob) error {
		return windows.CryptProtectData(in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, out)
	})
	if err != nil {
		return fmt.Errorf("encrypt password: %w", err)
	}

	return replace(passwordFile, out)
}

// Password returns the password stored by SavePassword.
func Password() (string, error) {
	d, err := Dir()
	if err != nil {
		return "", err
	}

	data, err := os.ReadFile(filepath.Join(d, passwordFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNoPassword
	}

	if err != nil {
		return "", err
	}

	out, err := dpapi(data, func(in, out *windows.DataBlob) error {
		return windows.CryptUnprotectData(in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, out)
	})
	if err != nil {
		return "", fmt.Errorf("%w (the stored one cannot be read: %w)", ErrNoPassword, err)
	}

	return string(out), nil
}

// Forget removes the connection to the repository, its password and the local
// cache. Jobs and the repository itself stay.
func Forget() error {
	l, err := Local()
	if err != nil {
		return err
	}

	// The connection goes first: without it nothing uses the rest.
	if err := os.Remove(l.ConfigFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	err = os.Remove(filepath.Join(filepath.Dir(l.ConfigFile), passwordFile))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}

	return errors.Join(err, os.RemoveAll(l.CacheDir))
}

func dpapi(data []byte, call func(in, out *windows.DataBlob) error) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty")
	}

	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}

	var out windows.DataBlob
	if err := call(&in, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) //nolint:errcheck

	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...), nil
}
