package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"

	"github.com/wailsapp/wails/v3/pkg/application"
	"golang.org/x/sys/windows"

	"shadowvault/internal/config"
	"shadowvault/internal/ipc"
	"shadowvault/internal/repo"
)

// Backend is what the page can call.
type Backend struct{ app *application.App }

// Call passes a request on to the service.
func (b *Backend) Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	var out json.RawMessage
	return out, ipc.Call(ctx, method, params, &out)
}

// ServiceState is one of the states defined by package ipc.
func (b *Backend) ServiceState() (string, error) { return ipc.ServiceState() }

// StartService starts the service, installing it if necessary.
func (b *Backend) StartService() error {
	state, err := ipc.ServiceState()
	if err != nil {
		return err
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}

	command := "start"
	if state == ipc.Missing {
		command = "install"
	}

	out, err := hidden(filepath.Join(filepath.Dir(exe), "shadowvaultd.exe"), command).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %w", strings.TrimSpace(string(out)), err)
	}

	return nil
}

func hidden(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}

	return cmd
}

func (b *Backend) dialog(title string) *application.OpenFileDialogStruct {
	d := b.app.Dialog.OpenFile().SetTitle(title).ShowHiddenFiles(true)
	if home, err := os.UserHomeDir(); err == nil {
		d.SetDirectory(home)
	}

	if w := b.app.Window.Current(); w != nil {
		d.AttachToWindow(w)
	}

	return d
}

// picked makes cancelling a dialog not an error. Wails keeps the error value for
// it in an internal package.
func picked(path string, err error) (string, error) {
	if err != nil && err.Error() == "cancelled by user" {
		return "", nil
	}

	return path, err
}

// PickFolder asks for a folder; the result is empty if the user cancels.
func (b *Backend) PickFolder(title string) (string, error) {
	return picked(b.dialog(title).CanChooseDirectories(true).CanChooseFiles(false).PromptForSingleSelection())
}

// PickFile asks for a file; the result is empty if the user cancels.
func (b *Backend) PickFile(title string) (string, error) {
	return picked(b.dialog(title).CanChooseFiles(true).PromptForSingleSelection())
}

// PickNewFile asks for the name of a virtual disk to create.
func (b *Backend) PickNewFile(name string) (string, error) {
	return b.pickNew(name, "Virtual disk", ".vhdx")
}

// SaveRecoveryFile makes a recovery file and asks where to save it. The result
// is empty if the user cancels.
func (b *Backend) SaveRecoveryFile(ctx context.Context, password string) (string, error) {
	var data []byte
	if err := ipc.Call(ctx, ipc.RecoveryFile, password, &data); err != nil {
		return "", err
	}

	host, err := os.Hostname()
	if err != nil {
		host = "computer"
	}

	path, err := b.pickNew(strings.ToLower(host)+repo.RecoveryExt, "ShadowVault recovery file", repo.RecoveryExt)
	if err != nil || path == "" {
		return "", err
	}

	return path, os.WriteFile(path, data, 0o600)
}

func (b *Backend) pickNew(name, kind, ext string) (string, error) {
	d := b.app.Dialog.SaveFile().SetFilename(name).AddFilter(kind, "*"+ext)
	if w := b.app.Window.Current(); w != nil {
		d.AttachToWindow(w)
	}

	path, err := picked(d.PromptForSingleSelection())
	if err == nil && path != "" && !strings.EqualFold(filepath.Ext(path), ext) {
		path += ext
	}

	return path, err
}

// OpenFolder shows a folder in Explorer, or the one that a file is in.
func (b *Backend) OpenFolder(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return errors.New("it is no longer there")
	}

	if !info.IsDir() {
		path = filepath.Dir(path)
	}

	return exec.Command("explorer.exe", path).Start()
}

// The tray icon is started by a scheduled task: programs that need administrator
// rights are not allowed among the ordinary startup programs.

func taskName() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}

	return config.ServiceName() + ` tray\` + u.Uid, nil
}

// Autostart reports whether the tray icon appears at sign-in.
func (b *Backend) Autostart() (bool, error) {
	name, err := taskName()
	if err != nil {
		return false, err
	}

	return hidden("schtasks.exe", "/query", "/tn", name).Run() == nil, nil
}

// SetAutostart turns the tray icon at sign-in on or off.
func (b *Backend) SetAutostart(on bool) error {
	name, err := taskName()
	if err != nil {
		return err
	}

	if !on {
		return schtasks("/delete", "/f", "/tn", name)
	}

	u, err := user.Current()
	if err != nil {
		return err
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}

	f, err := os.CreateTemp("", "shadowvault-*.xml")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) //nolint:errcheck

	_, err = f.Write(utf16File(taskXML(u.Uid, exe)))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}

	return schtasks("/create", "/f", "/tn", name, "/xml", f.Name())
}

func schtasks(args ...string) error {
	if out, err := hidden("schtasks.exe", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("task scheduler: %s", strings.TrimSpace(string(out)))
	}

	return nil
}

// taskXML describes the task. The schtasks options cannot express its settings:
// by default a task is not started on battery power, and is ended after 3 days.
func taskXML(userID, exe string) string {
	quote := func(s string) string {
		var b strings.Builder
		xml.EscapeText(&b, []byte(s)) //nolint:errcheck // cannot fail
		return b.String()
	}

	return `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Shows the ShadowVault tray icon at sign-in.</Description></RegistrationInfo>
  <Triggers><LogonTrigger><UserId>` + quote(userID) + `</UserId></LogonTrigger></Triggers>
  <Principals><Principal id="Author"><UserId>` + quote(userID) + `</UserId><LogonType>InteractiveToken</LogonType><RunLevel>HighestAvailable</RunLevel></Principal></Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
  </Settings>
  <Actions Context="Author"><Exec><Command>` + quote(exe) + `</Command><Arguments>-tray</Arguments></Exec></Actions>
</Task>`
}

func utf16File(s string) []byte {
	out := []byte{0xff, 0xfe}
	for _, c := range utf16.Encode([]rune(s)) {
		out = append(out, byte(c), byte(c>>8))
	}

	return out
}
