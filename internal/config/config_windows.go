// Package config locates and protects shadowvault's files on this computer.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"shadowvault/internal/repo"
)

// ErrNotSetUp means no repository has been configured on this computer.
var ErrNotSetUp = errors.New("no repository is set up on this computer; run \"shadowvault init\" or \"shadowvault connect\" as administrator")

// Dir returns the settings folder: SHADOWVAULT_HOME if set, otherwise one under
// ProgramData, which the service and administrators share.
func Dir() (string, error) {
	if d := os.Getenv("SHADOWVAULT_HOME"); d != "" {
		return filepath.Abs(d)
	}

	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return "", err
	}

	return filepath.Join(base, "ShadowVault"), nil
}

// Local returns where the repository connection is kept.
func Local() (repo.Local, error) {
	d, err := Dir()
	if err != nil {
		return repo.Local{}, err
	}

	return repo.Local{ConfigFile: filepath.Join(d, "repository.json"), CacheDir: filepath.Join(d, "cache")}, nil
}

// Existing is Local, but fails if no repository has been set up.
func Existing() (repo.Local, error) {
	l, err := Local()
	if err != nil {
		return l, err
	}

	f, err := os.Open(l.ConfigFile)
	if errors.Is(err, os.ErrNotExist) {
		return l, ErrNotSetUp
	}

	if errors.Is(err, os.ErrPermission) {
		return l, fmt.Errorf("%w; run as administrator", err)
	}

	if err != nil {
		return l, err
	}

	return l, f.Close()
}

// Protect creates the settings folder and limits it to administrators and the
// system. By default any user could read or plant files under ProgramData.
func Protect() error {
	d, err := Dir()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}

	sd, err := windows.SecurityDescriptorFromString("O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	if err != nil {
		return err
	}

	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}

	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}

	err = windows.SetNamedSecurityInfo(d, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		owner, nil, dacl, nil)
	if err != nil {
		return fmt.Errorf("protect %s (are you running as administrator?): %w", d, err)
	}

	return nil
}
