// Package vss reads files from volume shadow copies, so that files which are
// open or locked can be backed up as they were at one moment.
//
// It uses the VSS API rather than WMI for two reasons: applications are asked
// to write out their data first, and Windows deletes the shadow copy by itself,
// within about six minutes, if this process dies.
package vss

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ErrUnsupported means the volume cannot have shadow copies: it is a network
// drive, or uses a file system such as FAT32 or exFAT.
var ErrUnsupported = errors.New("this drive does not support shadow copies")

const (
	createTimeout = 10 * time.Minute // for one attempt; Windows normally gives up earlier
	busyTimeout   = 10 * time.Minute // for other programs to finish creating theirs
	closeTimeout  = 2 * time.Minute
	pollInterval  = 250 // milliseconds
)

// Shadow is a shadow copy of the volume holding one file or folder.
type Shadow struct {
	// Path is where the file or folder is found inside the shadow copy. For the
	// root of a volume it ends in a backslash.
	Path string
	// Devices are the shadow copies made by CreateForImage, in the order asked
	// for, without a backslash at the end.
	Devices []string
	// Warnings lists applications that did not prepare their data. Their files
	// are saved as they would be found after a power failure.
	Warnings []string

	b   *components
	set windows.GUID
}

// createMu serializes creation, of which Windows allows one at a time.
var createMu sync.Mutex

// Create makes a shadow copy of the volume that holds path. Close must be
// called when it is no longer needed.
func Create(ctx context.Context, path string) (*Shadow, error) {
	volume, rel, err := locate(path)
	if err != nil {
		return nil, err
	}

	s, err := createSet(ctx, []string{volume}, false)
	if err != nil {
		return nil, err
	}

	s.Path = s.Devices[0] + `\` + rel

	return s, nil
}

// CreateForImage makes shadow copies of volumes, given as \\?\Volume{...}\, at
// one moment. Unlike Create it keeps files that Windows normally drops from
// shadow copies because they can be recreated, such as Outlook's .ost files.
func CreateForImage(ctx context.Context, volumes []string) (*Shadow, error) {
	return createSet(ctx, volumes, true)
}

func createSet(ctx context.Context, volumes []string, everything bool) (*Shadow, error) {
	if err := initCOM(); err != nil {
		return nil, err
	}

	createMu.Lock()
	defer createMu.Unlock()

	for start := time.Now(); ; {
		s, err := create(ctx, volumes, everything)
		if err == nil {
			return s, nil
		}

		if !errors.Is(err, errInProgress) || time.Since(start) > busyTimeout {
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// locate splits path into its volume, as \\?\Volume{...}\, and the rest. It
// follows links in the parent folders, which may lead to another volume, but
// not path itself.
func locate(path string) (volume, rel string, err error) {
	path, err = filepath.Abs(path)
	if err != nil {
		return "", "", err
	}

	dir, base := filepath.Split(path)

	name, err := windows.UTF16PtrFromString(longPath(dir))
	if err != nil {
		return "", "", err
	}

	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", "", &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	const volumeNameGUID = 1

	buf := make([]uint16, windows.MAX_LONG_PATH)

	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), volumeNameGUID)
	if err != nil || int(n) > len(buf) { // network drives have no volume name
		return "", "", ErrUnsupported
	}

	full := windows.UTF16ToString(buf[:n])

	end := strings.Index(full, `}\`)
	if !strings.HasPrefix(full, `\\?\Volume{`) || end < 0 {
		return "", "", ErrUnsupported
	}

	volume, rel = full[:end+2], full[end+2:]
	if rel != "" && base != "" {
		rel += `\`
	}

	return volume, rel + base, nil
}

func longPath(path string) string {
	switch {
	case strings.HasPrefix(path, `\\?\`), strings.HasPrefix(path, `\\.\`):
		return path
	case strings.HasPrefix(path, `\\`):
		return `\\?\UNC\` + path[2:]
	default:
		return `\\?\` + path
	}
}

func create(ctx context.Context, volumes []string, everything bool) (_ *Shadow, err error) {
	ctx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()

	b, err := newComponents()
	if err != nil {
		return nil, err
	}

	prepared := false

	defer func() {
		if err != nil {
			if prepared {
				b.call("abort", vtAbortBackup) //nolint:errcheck
			}

			b.release()
		}
	}()

	const (
		contextBackup = 0 // applications take part; deleted when released
		backupCopy    = 5 // does not affect other backup programs' history
	)

	if err := b.call("initialize", vtInitializeForBackup, 0); err != nil {
		return nil, err
	}

	if err := b.call("set context", vtSetContext, contextBackup); err != nil {
		return nil, err
	}

	if err := b.call("set backup type", vtSetBackupState, 0, 0, backupCopy, 0); err != nil {
		return nil, err
	}

	if everything {
		if err := b.call("keep all files", vtDisableWriterClasses, &optimizationWriter, 1); err != nil {
			return nil, err
		}
	}

	if err := b.async(ctx, "ask applications to take part", vtGatherWriterMetadata); err != nil {
		return nil, err
	}

	var (
		none windows.GUID
		s    = &Shadow{b: b}
		vols = make([]*uint16, len(volumes))
		ids  = make([]windows.GUID, len(volumes))
	)

	for i, volume := range volumes {
		if vols[i], err = windows.UTF16PtrFromString(volume); err != nil {
			return nil, err
		}

		var supported int32
		if err := b.call("check the drive", vtIsVolumeSupported, none, vols[i], &supported); err != nil {
			return nil, err
		}

		// Windows claims to support FAT32, but then finds no room for the copy.
		if supported == 0 || !preservesChanges(vols[i]) {
			return nil, ErrUnsupported
		}
	}

	if err := b.call("start", vtStartSnapshotSet, &s.set); err != nil {
		return nil, err
	}

	prepared = true

	for i, vol := range vols {
		if err := b.call("add the drive", vtAddToSnapshotSet, vol, none, &ids[i]); err != nil {
			return nil, err
		}
	}

	if err := b.async(ctx, "prepare applications", vtPrepareForBackup); err != nil {
		return nil, err
	}

	if err := b.async(ctx, "create", vtDoSnapshotSet); err != nil {
		return nil, err
	}

	if s.Warnings, err = b.failedWriters(ctx); err != nil {
		s.Warnings = []string{"could not check whether applications prepared their data: " + err.Error()}
	}

	for _, id := range ids {
		var p snapshotProp
		if err := b.call("find the result", vtGetSnapshotProperties, id, &p); err != nil {
			return nil, err
		}

		s.Devices = append(s.Devices, windows.UTF16PtrToString(p.DeviceObject))
		procFreeProp.Call(uintptr(unsafe.Pointer(&p))) //nolint:errcheck
	}

	return s, nil
}

func preservesChanges(volume *uint16) bool {
	var name [windows.MAX_PATH + 1]uint16
	if windows.GetVolumeInformation(volume, nil, 0, nil, nil, nil, &name[0], uint32(len(name))) != nil {
		return true // let Windows decide
	}

	fileSystem := windows.UTF16ToString(name[:])

	return fileSystem == "NTFS" || fileSystem == "ReFS"
}

// Close deletes the shadow copy.
func (s *Shadow) Close() error {
	if s.b == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()

	// Only tells applications that the backup is over; nothing depends on it.
	s.b.async(ctx, "finish", vtBackupComplete) //nolint:errcheck

	err := s.b.deleteSet(s.set)

	// Also deletes the shadow copy, if the call above could not.
	s.b.release()
	s.b = nil

	return err
}

// Check reports an error if the shadow copy has disappeared. Windows deletes
// it early when it runs out of space to preserve the original data.
func (s *Shadow) Check() error {
	for _, device := range s.Devices {
		d, err := os.Open(device + `\`)
		if err == nil {
			_, err = d.Readdirnames(1)
			d.Close() //nolint:errcheck
		}

		if err != nil && !errors.Is(err, io.EOF) { // which an empty drive gives
			return fmt.Errorf("the shadow copy was lost during the backup, possibly because the drive is almost full: %w", err)
		}
	}

	return nil
}

// optimizationWriter deletes from a new shadow copy what the registry key
// FilesNotToSnapshot lists.
var optimizationWriter = windows.GUID{Data1: 0x4dc3bdd4, Data2: 0xab48, Data3: 0x4d07, Data4: [8]byte{0xad, 0xb0, 0x3b, 0xee, 0x29, 0x26, 0xfd, 0x7f}}

// Positions in the IVssBackupComponents and IVssAsync method tables.
const (
	vtRelease               = 2
	vtInitializeForBackup   = 5
	vtSetBackupState        = 6
	vtGatherWriterMetadata  = 9
	vtPrepareForBackup      = 14
	vtAbortBackup           = 15
	vtGatherWriterStatus    = 16
	vtGetWriterStatusCount  = 17
	vtFreeWriterStatus      = 18
	vtGetWriterStatus       = 19
	vtBackupComplete        = 27
	vtSetContext            = 35
	vtStartSnapshotSet      = 36
	vtAddToSnapshotSet      = 37
	vtDoSnapshotSet         = 38
	vtDeleteSnapshots       = 39
	vtGetSnapshotProperties = 42
	vtIsVolumeSupported     = 44
	vtDisableWriterClasses  = 45

	vtAsyncCancel      = 3
	vtAsyncWait        = 4
	vtAsyncQueryStatus = 5
)

// snapshotProp is VSS_SNAPSHOT_PROP.
type snapshotProp struct {
	ID, SetID          windows.GUID
	Count              int32
	DeviceObject       *uint16
	OriginalVolume     *uint16
	OriginatingMachine *uint16
	ServiceMachine     *uint16
	ExposedName        *uint16
	ExposedPath        *uint16
	Provider           windows.GUID
	Attributes         int32
	Created            int64
	Status             int32
}

var (
	vssapi       = windows.NewLazySystemDLL("vssapi.dll")
	procCreate   = vssapi.NewProc("CreateVssBackupComponentsInternal")
	procFreeProp = vssapi.NewProc("VssFreeSnapshotPropertiesInternal")

	ole32            = windows.NewLazySystemDLL("ole32.dll")
	procMTA          = ole32.NewProc("CoIncrementMTAUsage")
	procInitSecurity = ole32.NewProc("CoInitializeSecurity")

	procFreeString = windows.NewLazySystemDLL("oleaut32.dll").NewProc("SysFreeString")
)

type hresult uint32

const (
	errAccessDenied  hresult = 0x80070005
	errNotFound      hresult = 0x80042308
	errNotSupported  hresult = 0x8004230C
	errInProgress    hresult = 0x80042316
	errNoStorage     hresult = 0x8004231F
	errTooMany       hresult = 0x80042317
	errFlushTimeout  hresult = 0x80042313
	errHoldTimeout   hresult = 0x80042314
	asyncFinished    hresult = 0x0004230A
	asyncCancelled   hresult = 0x0004230B
	errRPCTooLate    hresult = 0x80010119
	firstFailedState         = 6 // VSS_WRITER_STATE: this and later values are failures
)

func (h hresult) Error() string {
	text := map[hresult]string{
		errAccessDenied: "administrator rights are required",
		errInProgress:   "another program is creating a shadow copy",
		errNoStorage:    "not enough free space on the drive",
		errTooMany:      "the drive already has too many shadow copies",
		errFlushTimeout: "the drive is too busy",
		errHoldTimeout:  "the drive is too busy",
	}[h]
	if text == "" {
		text = "Windows error"
	}

	return fmt.Sprintf("%s (%#x)", text, uint32(h))
}

// Is makes the codes for an unsuitable volume match ErrUnsupported.
func (h hresult) Is(target error) bool {
	return target == ErrUnsupported && (h == errNotFound || h == errNotSupported)
}

// initCOM prepares this process for COM calls from any thread, and lets the
// accounts that applications' VSS writers run under call back into it.
var initCOM = sync.OnceValue(func() error {
	if err := vssapi.Load(); err != nil {
		return err
	}

	var cookie uintptr
	if r, _, _ := procMTA.Call(uintptr(unsafe.Pointer(&cookie))); int32(r) < 0 {
		return fmt.Errorf("initialize COM: %w", hresult(r))
	}

	relative, err := windows.SecurityDescriptorFromString("O:BAG:BAD:(A;;0x3;;;SY)(A;;0x3;;;BA)(A;;0x3;;;LS)(A;;0x3;;;NS)")
	if err != nil {
		return err
	}

	sd, err := relative.ToAbsolute()
	if err != nil {
		return err
	}

	const (
		packetPrivacy = 6
		identify      = 2
		noCustomMarsh = 0x2000 // EOAC_NO_CUSTOM_MARSHAL
		disableAAA    = 0x1000 // EOAC_DISABLE_AAA
	)

	r, _, _ := procInitSecurity.Call(uintptr(unsafe.Pointer(sd)), ^uintptr(0), 0, 0, packetPrivacy, identify, 0, noCustomMarsh|disableAAA, 0)
	if int32(r) < 0 && hresult(r) != errRPCTooLate { // too late: something else in this process set it
		return fmt.Errorf("initialize COM security: %w", hresult(r))
	}

	return nil
})

// comObject is a pointer to a COM object, whose first field is its method table.
type comObject struct{ methods *[64]uintptr }

// invoke calls a method. Arguments are ints, GUIDs passed by value, or pointers.
// Passing pointers as interfaces moves what they point to onto Go's heap, where
// it keeps its address; KeepAlive stops it being freed during the call.
func (o *comObject) invoke(method int, args ...any) hresult {
	raw := []uintptr{uintptr(unsafe.Pointer(o))}

	for i, arg := range args {
		switch v := arg.(type) {
		case int:
			raw = append(raw, uintptr(v))
		case windows.GUID:
			// ARM64 passes the two halves in registers, x64 a pointer to a copy.
			if runtime.GOARCH == "arm64" {
				half := *(*[2]uintptr)(unsafe.Pointer(&v))
				raw = append(raw, half[0], half[1])
			} else {
				c := &v
				args[i] = c
				raw = append(raw, uintptr(unsafe.Pointer(c)))
			}
		default:
			raw = append(raw, reflect.ValueOf(v).Pointer())
		}
	}

	r, _, _ := syscall.SyscallN(o.methods[method], raw...)
	runtime.KeepAlive(args)

	return hresult(r)
}

// components wraps IVssBackupComponents.
type components struct{ obj *comObject }

func newComponents() (*components, error) {
	b := &components{}

	r, _, _ := procCreate.Call(uintptr(unsafe.Pointer(&b.obj)))
	if int32(r) < 0 {
		return nil, fmt.Errorf("shadow copy: %w", hresult(r))
	}

	return b, nil
}

func (b *components) release() { b.obj.invoke(vtRelease) }

func (b *components) call(what string, method int, args ...any) error {
	if r := b.obj.invoke(method, args...); int32(r) < 0 {
		return fmt.Errorf("shadow copy: %s: %w", what, r)
	}

	return nil
}

// async calls a method that runs in the background, and waits for it.
func (b *components) async(ctx context.Context, what string, method int) error {
	var op *comObject
	if err := b.call(what, method, &op); err != nil {
		return err
	}
	defer op.invoke(vtRelease)

	for {
		if r := op.invoke(vtAsyncWait, pollInterval); int32(r) < 0 {
			return fmt.Errorf("shadow copy: %s: %w", what, r)
		}

		var status hresult
		if r := op.invoke(vtAsyncQueryStatus, &status, 0); int32(r) < 0 {
			return fmt.Errorf("shadow copy: %s: %w", what, r)
		}

		switch {
		case status == asyncFinished:
			return nil
		case status == asyncCancelled:
			return fmt.Errorf("shadow copy: %s: %w", what, context.Cause(ctx))
		case int32(status) < 0:
			return fmt.Errorf("shadow copy: %s: %w", what, status)
		case ctx.Err() != nil:
			op.invoke(vtAsyncCancel)
		}
	}
}

// failedWriters lists the applications that could not prepare their data.
func (b *components) failedWriters(ctx context.Context) ([]string, error) {
	if err := b.async(ctx, "check applications", vtGatherWriterStatus); err != nil {
		return nil, err
	}
	defer b.call("free", vtFreeWriterStatus) //nolint:errcheck

	var n uint32
	if err := b.call("count applications", vtGetWriterStatusCount, &n); err != nil {
		return nil, err
	}

	var out []string

	for i := range n {
		var (
			instance, writer windows.GUID
			name             *uint16
			state            int32
			failure          hresult
		)

		err := b.call("check application", vtGetWriterStatus, int(i), &instance, &writer, &name, &state, &failure)
		if err != nil {
			return out, err
		}

		if state >= firstFailedState || int32(failure) < 0 {
			out = append(out, fmt.Sprintf("%s did not prepare its data (state %d, %#x)", windows.UTF16PtrToString(name), state, uint32(failure)))
		}

		procFreeString.Call(uintptr(unsafe.Pointer(name))) //nolint:errcheck
	}

	return out, nil
}

func (b *components) deleteSet(set windows.GUID) error {
	const objectSnapshotSet = 2

	var (
		deleted int32
		failed  windows.GUID
	)

	return b.call("delete", vtDeleteSnapshots, set, objectSnapshotSet, 1, &deleted, &failed)
}
