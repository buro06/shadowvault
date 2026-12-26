package vss

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestMain lets the test binary act as a separate process that can be killed.
func TestMain(m *testing.M) {
	if path := os.Getenv("SHADOWVAULT_TEST_SHADOW"); path != "" {
		s, err := Create(context.Background(), path)
		if err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}

		fmt.Println(s.Path)
		time.Sleep(time.Hour)
	}

	os.Exit(m.Run())
}

// Windows, not this program, must clean up after a crash.
func TestKilledProcessLeavesNoShadowCopy(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs administrator rights")
	}

	if testing.Short() {
		t.Skip("takes about six minutes")
	}

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "SHADOWVAULT_TEST_SHADOW="+t.TempDir())

	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	line, _ := bufio.NewReader(out).ReadString('\n')
	path := strings.TrimSpace(line)

	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("no shadow copy to test with: %q, %v", line, err)
	}

	cmd.Process.Kill()
	cmd.Wait()

	for start := time.Now(); ; time.Sleep(2 * time.Second) {
		if _, err := os.Lstat(path); err != nil {
			t.Logf("gone after %s", time.Since(start).Round(time.Second))
			return
		}

		if time.Since(start) > 10*time.Minute {
			t.Fatalf("%s still exists", path)
		}
	}
}

func TestLocate(t *testing.T) {
	windowsDir := os.Getenv("SystemRoot")

	volume, rel, err := locate(windowsDir)
	if err != nil || !strings.HasPrefix(volume, `\\?\Volume{`) || !strings.HasSuffix(volume, `}\`) || !strings.EqualFold(rel, filepath.Base(windowsDir)) {
		t.Errorf("locate(%s) = %q, %q, %v", windowsDir, volume, rel, err)
	}

	root := filepath.VolumeName(windowsDir) + `\`
	if v, rel, err := locate(root); err != nil || v != volume || rel != "" {
		t.Errorf("locate(%s) = %q, %q, %v; want %q and an empty path", root, v, rel, err, volume)
	}

	file := filepath.Join(windowsDir, "System32", "drivers", "etc", "hosts")
	if v, rel, err := locate(file); err != nil || v != volume || !strings.EqualFold(volume+rel, volume+file[len(root):]) {
		t.Errorf("locate(%s) = %q, %q, %v", file, v, rel, err)
	}

	if _, _, err := locate(`\\localhost\C$\Windows`); !errors.Is(err, ErrUnsupported) {
		t.Errorf("locate on a network drive: %v, want ErrUnsupported", err)
	}
}

// Windows drops Outlook's .ost files from normal shadow copies. A system image
// must have them.
func TestImageKeepsOutlookFiles(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs administrator rights")
	}

	local, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(local, "Microsoft", "Outlook")
	if err := os.Mkdir(dir, 0o700); err == nil {
		t.Cleanup(func() { os.Remove(dir) })
	}

	file := filepath.Join(dir, "shadowvault-test.ost")
	if err := os.WriteFile(file, []byte("mail"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(file) })

	volume, rel, err := locate(file)
	if err != nil {
		t.Fatal(err)
	}

	s, err := CreateForImage(t.Context(), []string{volume})
	if err != nil {
		t.Fatal(err)
	}

	if data, err := os.ReadFile(s.Devices[0] + `\` + rel); err != nil || string(data) != "mail" {
		t.Errorf("in a shadow copy for images: %q, %v", data, err)
	}

	if err := errors.Join(s.Check(), s.Close()); err != nil {
		t.Error(err)
	}

	// Shows that the test tests something.
	s, err = Create(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, err := os.Stat(s.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("in a normal shadow copy: %v, want it to be missing", err)
	}
}
