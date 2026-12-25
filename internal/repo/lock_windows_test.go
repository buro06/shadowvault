package repo

import (
	"testing"

	"golang.org/x/sys/windows"
)

// lockFile creates a file and holds it open with no sharing allowed.
func lockFile(t *testing.T, name string) {
	t.Helper()

	write(t, name, []byte("locked"))

	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}

	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { windows.CloseHandle(h) })
}
