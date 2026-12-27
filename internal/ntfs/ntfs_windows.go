// Package ntfs captures and reapplies the NTFS metadata that Go and Kopia do
// not handle: security descriptors, attributes, creation times, alternate data
// streams, and reparse points (junctions and symbolic links).
package ntfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ErrUnsupportedReparse means the item is a reparse point other than a
// junction, mount point, symbolic link or app alias.
var ErrUnsupportedReparse = errors.New("unsupported reparse point")

const (
	securityParts = windows.OWNER_SECURITY_INFORMATION | windows.GROUP_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION

	restorableAttributes = windows.FILE_ATTRIBUTE_READONLY | windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_SYSTEM |
		windows.FILE_ATTRIBUTE_ARCHIVE | windows.FILE_ATTRIBUTE_NOT_CONTENT_INDEXED

	shareAll    = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	openItself  = windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT
	maxReparse  = 16 << 10
	daclInherit = 0x0100     // SE_DACL_AUTO_INHERIT_REQ
	daclAuto    = 0x0400     // SE_DACL_AUTO_INHERITED
	tagAppAlias = 0x8000001B // IO_REPARSE_TAG_APPEXECLINK, used by Store apps
)

// Record is the metadata of one file, directory or link. It is stored in
// repositories, so existing field names and meanings must not change.
type Record struct {
	Path     string   `json:"p"` // relative to the backed-up item; "" is the item itself
	Dir      bool     `json:"d,omitempty"`
	Attr     uint32   `json:"a"`
	Created  int64    `json:"c"` // Windows FILETIME
	Modified int64    `json:"m"` // Windows FILETIME
	Security []byte   `json:"s,omitempty"`
	Reparse  []byte   `json:"r,omitempty"`
	Streams  []Stream `json:"x,omitempty"`
}

// Stream is an alternate data stream. Key locates its contents.
type Stream struct {
	Name string `json:"n"`
	Key  string `json:"k"`
}

type basicInfo struct {
	Created, Accessed, Written, Changed int64
	Attributes                          uint32
	_                                   uint32
}

var (
	enableOnce  sync.Once
	procGetSec  = windows.NewLazySystemDLL("advapi32.dll").NewProc("GetKernelObjectSecurity")
	reparseTags = map[uint32]bool{windows.IO_REPARSE_TAG_MOUNT_POINT: true, windows.IO_REPARSE_TAG_SYMLINK: true, tagAppAlias: true}
)

// IsLink reports whether a type of reparse point can be captured and restored.
func IsLink(tag uint32) bool { return reparseTags[tag] }

// EnablePrivileges turns on the backup and restore privileges, which let an
// administrator read and write files regardless of their permissions. Accounts
// that do not hold them are limited to what their permissions allow.
func EnablePrivileges() {
	enableOnce.Do(func() {
		var token windows.Token
		if windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token) != nil {
			return
		}
		defer token.Close() //nolint:errcheck

		for _, name := range []string{"SeBackupPrivilege", "SeRestorePrivilege", "SeCreateSymbolicLinkPrivilege"} {
			p := windows.Tokenprivileges{PrivilegeCount: 1}
			p.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED

			if windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr(name), &p.Privileges[0].Luid) == nil {
				windows.AdjustTokenPrivileges(token, false, &p, 0, nil, nil) //nolint:errcheck
			}
		}
	})
}

// LongPath returns the \\?\ form of an absolute path, which has no length limit
// and keeps names ending in a dot or space intact.
func LongPath(path string) string {
	switch {
	case strings.HasPrefix(path, `\\?\`), strings.HasPrefix(path, `\\.\`):
		return path
	case strings.HasPrefix(path, `\\`):
		return `\\?\UNC\` + path[2:]
	default:
		return `\\?\` + path
	}
}

func open(path string, access, disposition, flags uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(LongPath(path))
	if err != nil {
		return 0, err
	}

	return windows.CreateFile(p, access, shareAll, nil, disposition, flags, 0)
}

// Capture reads an item's metadata without following links. Path and stream
// keys are left for the caller.
func Capture(path string) (Record, error) {
	h, err := open(path, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, openItself)
	if err != nil {
		return Record{}, fmt.Errorf("open: %w", err)
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	var info basicInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return Record{}, fmt.Errorf("read attributes: %w", err)
	}

	r := Record{
		Dir:      info.Attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0,
		Attr:     info.Attributes,
		Created:  info.Created,
		Modified: info.Written,
	}

	if r.Security, err = readSecurity(h); err != nil {
		return Record{}, fmt.Errorf("read permissions: %w", err)
	}

	if r.Streams, err = readStreams(h); err != nil {
		return Record{}, fmt.Errorf("list streams: %w", err)
	}

	return r, nil
}

// Version holds what Windows records when a file changes. If all of it is the
// same as before, so are the contents.
type Version struct {
	Modified, Changed int64
	// Journal is the position of the file's latest entry in the drive's change
	// journal, or 0 if the drive has none. It is the only field that moves when
	// a program changes a file through memory and keeps it open.
	Journal int64
}

// ReadVersion returns the file's current version.
func ReadVersion(path string) (Version, error) {
	h, err := open(path, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, openItself)
	if err != nil {
		return Version{}, err
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	var info basicInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return Version{}, err
	}

	v := Version{Modified: info.Written, Changed: info.Changed}

	const (
		readFileUSNData = 0x900EB // FSCTL_READ_FILE_USN_DATA
		usnOffset       = 24      // of Usn in USN_RECORD_V2
	)

	var n uint32

	buf := alignedBuffer(1024) // the record includes the name, of at most 510 bytes
	if windows.DeviceIoControl(h, readFileUSNData, nil, 0, &buf[0], uint32(len(buf)), &n, nil) == nil && n >= usnOffset+8 {
		v.Journal = int64(binary.LittleEndian.Uint64(buf[usnOffset:]))
	}

	return v, nil
}

// InUse reports whether any program has the file open or mapped into memory. It
// does not get in those programs' way, and returns false if it cannot tell.
func InUse(path string) bool {
	h, err := open(path, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, openItself)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	const processesUsingFile = 47 // FileProcessIdsUsingFileInformation

	var status windows.IO_STATUS_BLOCK

	buf := alignedBuffer(4096) // starts with the number of processes

	err = windows.NtQueryInformationFile(h, &status, &buf[0], uint32(len(buf)), processesUsingFile)
	if errors.Is(err, windows.STATUS_INFO_LENGTH_MISMATCH) || errors.Is(err, windows.STATUS_BUFFER_OVERFLOW) {
		return true // more processes than fit
	}

	return err == nil && binary.LittleEndian.Uint32(buf) > 0
}

// CaptureLink is Capture for junctions and symbolic links.
func CaptureLink(path string) (Record, error) {
	r, err := Capture(path)
	if err != nil {
		return Record{}, err
	}

	h, err := open(path, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, openItself)
	if err != nil {
		return Record{}, err
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	buf := make([]byte, maxReparse)

	var n uint32
	if err := windows.DeviceIoControl(h, windows.FSCTL_GET_REPARSE_POINT, nil, 0, &buf[0], uint32(len(buf)), &n, nil); err != nil {
		return Record{}, fmt.Errorf("read link: %w", err)
	}

	if tag := binary.LittleEndian.Uint32(buf); !reparseTags[tag] {
		return Record{}, fmt.Errorf("%w (type %#x)", ErrUnsupportedReparse, tag)
	}

	r.Reparse = buf[:n]

	return r, nil
}

func readSecurity(h windows.Handle) ([]byte, error) {
	buf := make([]byte, 512)

	for {
		var need uint32

		ok, _, err := procGetSec.Call(uintptr(h), securityParts, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&need)))
		if ok != 0 {
			return buf[:min(int(need), len(buf))], nil
		}

		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) || int(need) <= len(buf) {
			return nil, err
		}

		buf = make([]byte, need)
	}
}

func readStreams(h windows.Handle) ([]Stream, error) {
	buf := alignedBuffer(4096)

	for {
		err := windows.GetFileInformationByHandleEx(h, windows.FileStreamInfo, &buf[0], uint32(len(buf)))
		if err == nil {
			break
		}

		switch {
		case errors.Is(err, windows.ERROR_HANDLE_EOF): // a directory without streams
			return nil, nil
		case errors.Is(err, windows.ERROR_MORE_DATA), errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER):
			buf = alignedBuffer(2 * len(buf))
		case errors.Is(err, windows.ERROR_INVALID_PARAMETER), errors.Is(err, windows.ERROR_NOT_SUPPORTED): // not NTFS
			return nil, nil
		default:
			return nil, err
		}
	}

	var out []Stream

	for {
		next := binary.LittleEndian.Uint32(buf)
		size := binary.LittleEndian.Uint32(buf[4:])

		if size > 0 {
			name := windows.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(&buf[24])), size/2))
			if name != "::$DATA" {
				out = append(out, Stream{Name: name})
			}
		}

		if next == 0 {
			return out, nil
		}

		buf = buf[next:]
	}
}

// alignedBuffer returns n bytes aligned for structures holding 64-bit fields,
// which Windows insists on here. A plain []byte may start at any address.
func alignedBuffer(n int) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(&make([]uint64, (n+7)/8)[0])), n)
}

// OpenStream opens an alternate data stream for reading. Unlike os.Open it
// accepts stream names that contain path-like characters.
func OpenStream(path, stream string) (*os.File, error) {
	h, err := open(path+stream, windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return nil, err
	}

	return os.NewFile(uintptr(h), path+stream), nil
}

// Apply restores metadata to an existing file or directory, or creates the link
// if r describes one. stream opens the saved contents of an alternate data
// stream. Everything possible is applied; the error reports what was not.
func Apply(path string, r Record, stream func(Stream) (io.ReadCloser, error)) error {
	if r.Reparse != nil {
		if err := createLink(path, r); err != nil {
			return fmt.Errorf("create link: %w", err)
		}
	}

	var errs []error

	// Streams first: writing one changes the modification time, and is refused
	// once the read-only attribute or restrictive permissions are in place.
	for _, s := range r.Streams {
		if err := writeStream(path, s, stream); err != nil {
			errs = append(errs, fmt.Errorf("restore stream %s: %w", s.Name, err))
		}
	}

	h, err := open(path, windows.WRITE_DAC|windows.WRITE_OWNER|windows.FILE_WRITE_ATTRIBUTES, windows.OPEN_EXISTING, openItself)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("open to restore permissions: %w", err))...)
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	if err := writeSecurity(h, r.Security); err != nil {
		errs = append(errs, err)
	}

	info := basicInfo{Created: r.Created, Written: r.Modified, Attributes: r.Attr & restorableAttributes}
	if info.Attributes == 0 {
		info.Attributes = windows.FILE_ATTRIBUTE_NORMAL // zero would mean "leave unchanged"
	}

	if err := windows.SetFileInformationByHandle(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		errs = append(errs, fmt.Errorf("restore attributes: %w", err))
	}

	return errors.Join(errs...)
}

func writeStream(path string, s Stream, stream func(Stream) (io.ReadCloser, error)) error {
	// A stream name comes from the repository; it must not name another file.
	if !strings.HasPrefix(s.Name, ":") || strings.ContainsAny(s.Name, `\/`) {
		return errors.New("invalid stream name")
	}

	in, err := stream(s)
	if err != nil {
		return err
	}
	defer in.Close() //nolint:errcheck

	h, err := open(path+s.Name, windows.GENERIC_WRITE, windows.CREATE_ALWAYS, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return err
	}

	out := os.NewFile(uintptr(h), path+s.Name)
	_, err = io.Copy(out, in)

	return errors.Join(err, out.Close())
}

// writeSecurity stores the descriptor exactly as captured, including inherited
// entries, so access is the same wherever the item is restored.
func writeSecurity(h windows.Handle, raw []byte) error {
	const headerSize = 20
	if len(raw) < headerSize {
		return errors.New("restore permissions: saved permissions are damaged")
	}

	sdBytes := append([]byte(nil), raw...)

	// NTFS drops the auto-inherited flag unless this request flag is also set.
	if control := binary.LittleEndian.Uint16(sdBytes[2:]); control&daclAuto != 0 {
		binary.LittleEndian.PutUint16(sdBytes[2:], control|daclInherit)
	}

	sd := (*windows.SECURITY_DESCRIPTOR)(unsafe.Pointer(&sdBytes[0]))
	if !sd.IsValid() || int(sd.Length()) > len(sdBytes) {
		return errors.New("restore permissions: saved permissions are damaged")
	}

	err := windows.SetKernelObjectSecurity(h, securityParts, sd)
	if errors.Is(err, windows.ERROR_INVALID_OWNER) || errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
		if err := windows.SetKernelObjectSecurity(h, windows.DACL_SECURITY_INFORMATION, sd); err != nil {
			return fmt.Errorf("restore permissions: %w", err)
		}

		return fmt.Errorf("restore owner: %w", err)
	}

	if err != nil {
		return fmt.Errorf("restore permissions: %w", err)
	}

	return nil
}

func createLink(path string, r Record) error {
	if len(r.Reparse) < 8 || !reparseTags[binary.LittleEndian.Uint32(r.Reparse)] {
		return ErrUnsupportedReparse
	}

	// Kopia restores symbolic links but guesses file or directory from whether
	// the target exists yet. Replace its link with an exact copy.
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s: %w", filepath.Base(path), os.ErrExist)
		}

		if err := os.Remove(path); err != nil {
			return err
		}
	}

	if r.Dir {
		if err := os.Mkdir(path, 0o700); err != nil {
			return err
		}
	} else {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}

		if err := f.Close(); err != nil {
			return err
		}
	}

	h, err := open(path, windows.GENERIC_WRITE, windows.OPEN_EXISTING, openItself)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	var n uint32

	return windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &r.Reparse[0], uint32(len(r.Reparse)), nil, 0, &n, nil)
}
