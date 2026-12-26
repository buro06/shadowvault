package image

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	virtdisk         = windows.NewLazySystemDLL("virtdisk.dll")
	procCreateDisk   = virtdisk.NewProc("CreateVirtualDisk")
	procAttachDisk   = virtdisk.NewProc("AttachVirtualDisk")
	procPhysicalPath = virtdisk.NewProc("GetVirtualDiskPhysicalPath")
)

type storageType struct {
	Device uint32
	Vendor windows.GUID
}

// createParameters is CREATE_VIRTUAL_DISK_PARAMETERS, version 2.
type createParameters struct {
	Version            uint32
	_                  uint32
	ID                 windows.GUID
	Size               uint64
	BlockSize          uint32
	SectorSize         uint32
	PhysicalSectorSize uint32
	_                  uint32
	Parent, Source     *uint16
	OpenFlags          uint32
	ParentType         storageType
	SourceType         storageType
	Resiliency         windows.GUID
}

// VHDX is a new virtual disk file, attached without a drive letter. Windows
// detaches it by itself if this process dies.
type VHDX struct {
	Size int64

	file string
	vhd  windows.Handle
	disk windows.Handle
}

// CreateVHDX makes a virtual disk that grows with its contents.
func CreateVHDX(file string, size int64, sector int) (_ *VHDX, err error) {
	name, err := windows.UTF16PtrFromString(file)
	if err != nil {
		return nil, err
	}

	const (
		vhdxDevice    = 3
		noDriveLetter = 2
	)

	kind := storageType{vhdxDevice, windows.GUID{Data1: 0xec984aec, Data2: 0xa0f9, Data3: 0x47e9, Data4: [8]byte{0x90, 0x1f, 0x71, 0x41, 0x5a, 0x66, 0x34, 0x5b}}}
	params := createParameters{Version: 2, Size: uint64(size), BlockSize: 2 << 20, SectorSize: uint32(sector)}
	d := &VHDX{Size: size, file: file}

	r, _, _ := procCreateDisk.Call(uintptr(unsafe.Pointer(&kind)), uintptr(unsafe.Pointer(name)), 0, 0, 0, 0,
		uintptr(unsafe.Pointer(&params)), 0, uintptr(unsafe.Pointer(&d.vhd)))
	if r != 0 {
		return nil, &os.PathError{Op: "create", Path: file, Err: windows.Errno(r)}
	}

	defer func() {
		if err != nil {
			err = errors.Join(err, d.Discard())
		}
	}()

	attach := struct{ version, reserved uint32 }{version: 1}

	r, _, _ = procAttachDisk.Call(uintptr(d.vhd), 0, noDriveLetter, 0, uintptr(unsafe.Pointer(&attach)), 0)
	if r != 0 {
		return nil, fmt.Errorf("attach %s: %w", file, windows.Errno(r))
	}

	path := make([]uint16, windows.MAX_PATH)
	bytes := uint32(len(path) * 2)

	r, _, _ = procPhysicalPath.Call(uintptr(d.vhd), uintptr(unsafe.Pointer(&bytes)), uintptr(unsafe.Pointer(&path[0])))
	if r != 0 {
		return nil, fmt.Errorf("attach %s: %w", file, windows.Errno(r))
	}

	if d.disk, err = open(windows.UTF16ToString(path), windows.GENERIC_READ|windows.GENERIC_WRITE); err != nil {
		return nil, err
	}

	return d, nil
}

// WriteAt writes whole sectors.
func (d *VHDX) WriteAt(b []byte, at int64) (int, error) { return handleIO(d.disk).WriteAt(b, at) }

// Close detaches the finished disk.
func (d *VHDX) Close() error {
	err := windows.FlushFileBuffers(d.disk)
	return errors.Join(err, windows.CloseHandle(d.disk), windows.CloseHandle(d.vhd))
}

// Discard detaches the disk and deletes its file.
func (d *VHDX) Discard() error {
	if d.disk != 0 {
		windows.CloseHandle(d.disk) //nolint:errcheck
	}

	windows.CloseHandle(d.vhd) //nolint:errcheck

	return os.Remove(d.file)
}

// FreeSpace returns how much can be written to a folder.
func FreeSpace(dir string) (int64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}

	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return 0, &os.PathError{Op: "check free space", Path: dir, Err: err}
	}

	return int64(free), nil
}
