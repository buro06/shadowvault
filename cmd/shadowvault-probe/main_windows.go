// Command shadowvault-probe checks whether recovery can work from the Windows
// installation environment: network, server, repository, memory and disk. It is
// a development tool and is not published.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/term"

	"shadowvault/internal/image"
	"shadowvault/internal/repo"
)

const (
	downloadLimit = 100 << 20
	downloadTime  = 10 * time.Second
	diskBlock     = 1 << 20
	diskBlocks    = 64 // at each of three places
	mb            = 1 << 20
	gb            = 1 << 30
)

var (
	report bytes.Buffer // everything shown, except what was typed
	input  = bufio.NewReader(os.Stdin)
)

func say(format string, a ...any) {
	s := fmt.Sprintf(format, a...) + "\r\n"
	fmt.Print(s)
	report.WriteString(s)
}

func ask(question, preset string) string {
	if preset != "" {
		question += " [" + preset + "]"
	}

	fmt.Print(question + ": ")

	s, err := input.ReadString('\n')
	if err != nil && s == "" {
		return preset
	}

	if s = strings.TrimSpace(s); s == "" {
		return preset
	}

	return s
}

func askSecret(question string) string {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return ask(question, "")
	}

	fmt.Print(question + " (not shown): ")

	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()

	if err != nil {
		say("  could not read it: %v", err)
	}

	return string(b)
}

func main() {
	number := flag.Int("disk", -1, "number of the disk to write to, instead of being asked")
	force := flag.Bool("force", false, "with -disk: accept a disk that holds data, ALL OF WHICH IS LOST")
	key := flag.String("key", "", "SSH private key file, instead of a password")

	flag.Parse()

	if *force && *number < 0 {
		fmt.Fprintln(os.Stderr, "-force needs -disk with the disk's number")
		os.Exit(2)
	}

	ctx := context.Background()

	say("ShadowVault recovery test")
	say("Nothing is written to any disk unless you confirm it.")

	step("1. This computer", computer)

	dst := settings()
	dst.KeyFile = *key

	step("2. Network", func() error { return network() })

	online := step("3. Server", func() error { return server(ctx, &dst) })
	if online {
		step("4. Repository", func() error { return repository(ctx, dst) })
	}

	step("5. Writing to a disk", func() error { return disk(*number, *force) })

	if online {
		if name, err := upload(dst); err != nil {
			say("\r\nThe report could not be sent, so please photograph this screen: %v", err)
		} else {
			say("\r\nThe report was saved on the server as %s", name)
		}
	}

	ask("\r\nFinished. Press Enter to close", "")
}

func step(name string, f func() error) bool {
	say("\r\n== %s", name)

	err := f()
	if errors.Is(err, errSkipped) {
		say("RESULT %s: SKIPPED", name)
		return false
	}

	if err != nil {
		say("RESULT %s: FAILED: %v", name, err)
		return false
	}

	say("RESULT %s: OK", name)

	return true
}

// settings reads defaults from probe.txt next to the program. It never holds
// passwords or keys.
func settings() repo.SFTP {
	dst := repo.SFTP{Port: 22}

	exe, err := os.Executable()
	if err != nil {
		return dst
	}

	data, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "probe.txt"))
	if err != nil {
		return dst
	}

	for line := range strings.Lines(string(data)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")

		switch k {
		case "host":
			dst.Host = v
		case "user":
			dst.User = v
		case "path":
			dst.Path = v
		}
	}

	return dst
}

func installer() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\MiniNT`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}

	k.Close() //nolint:errcheck

	return true
}

func computer() error {
	v := windows.RtlGetVersion()
	say("Windows %d.%d.%d, installation or recovery environment: %v", v.MajorVersion, v.MinorVersion, v.BuildNumber, installer())

	exe, _ := os.Executable() //nolint:errcheck // information only
	say("Program: %s; clock: %s", exe, time.Now().Format(time.RFC3339))

	var firmware uint32

	kernel := windows.NewLazySystemDLL("kernel32.dll")
	if r, _, _ := kernel.NewProc("GetFirmwareType").Call(uintptr(unsafe.Pointer(&firmware))); r != 0 {
		say("Firmware: %s", map[uint32]string{1: "BIOS", 2: "UEFI"}[firmware])
	}

	secure := "unknown"

	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\SecureBoot\State`, registry.QUERY_VALUE); err == nil {
		if n, _, err := k.GetIntegerValue("UEFISecureBootEnabled"); err == nil {
			secure = map[bool]string{true: "on", false: "off"}[n != 0]
		}

		k.Close() //nolint:errcheck
	}

	say("Secure Boot: %s", secure)

	total, free := memory()
	say("Memory: %d MB, %d MB free", total/mb, free/mb)

	if n, err := image.FreeSpace(os.TempDir()); err == nil {
		say("Free in %s: %d MB", os.TempDir(), n/mb)
	}

	disks, err := image.Disks()
	for _, d := range disks {
		say("%s", describe(d))
	}

	if err != nil {
		say("  other disks: %v", err)
	}

	if len(disks) == 0 {
		return errors.New("no disks found; a storage driver may be missing")
	}

	return nil
}

func describe(d image.Disk) string {
	return fmt.Sprintf("Disk %d: %s, serial %q, %s, %.1f GB, %d-byte sectors, partition table: %s, partitions: %d, offline: %v, read-only: %v",
		d.Number, d.Name, d.Serial, d.Bus, float64(d.Size)/gb, d.SectorSize, d.Style, d.Partitions, d.Offline, d.ReadOnly)
}

func memory() (total, free uint64) {
	// MEMORYSTATUSEX
	m := struct {
		length, load                                          uint32
		total, free, totalPage, freePage, virt, freeVirt, ext uint64
	}{}
	m.length = uint32(unsafe.Sizeof(m))

	windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx").Call(uintptr(unsafe.Pointer(&m))) //nolint:errcheck

	return m.total, m.free
}

func addresses() (found []string) {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}

	for _, i := range all {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}

		list, err := i.Addrs()
		if err != nil {
			continue
		}

		for _, a := range list {
			if ip, ok := a.(*net.IPNet); ok && ip.IP.IsGlobalUnicast() {
				if v4 := ip.IP.To4(); v4 != nil && v4[0] == 169 && v4[1] == 254 {
					continue
				}

				found = append(found, i.Name+" "+a.String())
			}
		}
	}

	return found
}

func network() error {
	wait := func(d time.Duration) bool {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(time.Second) {
			if len(addresses()) > 0 {
				return true
			}
		}

		return false
	}

	start := time.Now()

	if !wait(20*time.Second) && installer() {
		say("No address yet; asking Windows to start its network")

		out, err := exec.Command("wpeutil", "InitializeNetwork").CombinedOutput()
		say("  wpeutil: %s (%v)", strings.TrimSpace(string(out)), err)
		wait(40 * time.Second)
	}

	found := addresses()
	if len(found) == 0 {
		return errors.New("no network address; a network driver or DHCP may be missing")
	}

	say("After %.0f s: %s", time.Since(start).Seconds(), strings.Join(found, "; "))

	return nil
}

func server(ctx context.Context, dst *repo.SFTP) error {
	dst.Host = ask("Server name or address", dst.Host)
	dst.User = ask("User name", dst.User)

	ips, err := net.DefaultResolver.LookupHost(ctx, dst.Host)
	if err != nil {
		return fmt.Errorf("find the server: %w", err)
	}

	say("%s is %s", dst.Host, strings.Join(ips, ", "))

	keys, err := repo.ScanHostKeys(ctx, dst.Host, dst.Port)
	if err != nil {
		return err
	}

	for _, k := range keys {
		kind, _, _ := strings.Cut(k.Key, " ")
		say("  %s %s", kind, k.Fingerprint)
		dst.HostKeys = append(dst.HostKeys, k.Key)
	}

	if ask("Are these your server's fingerprints? Type yes", "") != "yes" {
		return errors.New("fingerprints not confirmed")
	}

	if dst.KeyFile == "" {
		dst.Password = askSecret("SSH password")
	}

	if err := dst.Check(ctx); err != nil {
		return err
	}

	say("Logged in")

	return nil
}

func repository(ctx context.Context, dst repo.SFTP) error {
	dst.Path = ask("Repository folder on the server", dst.Path)
	password := askSecret("Repository password")

	dir, err := os.MkdirTemp("", "shadowvault-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir) //nolint:errcheck

	local := repo.Local{ConfigFile: filepath.Join(dir, "repo.config")}

	if err := repo.Connect(ctx, dst, local, password); err != nil {
		return err
	}

	r, err := repo.Open(ctx, local, password)

	// It can hold the SSH password, and is not needed any more.
	if err := errors.Join(err, os.RemoveAll(dir)); err != nil {
		return err
	}
	defer r.Close(ctx) //nolint:errcheck

	all, err := r.Snapshots(ctx)
	if err != nil {
		return err
	}

	var newest *repo.Snapshot

	for i, s := range all {
		if s.Image && (newest == nil || s.Start.After(newest.Start)) {
			newest = &all[i]
		}
	}

	say("Snapshots: %d", len(all))

	if newest == nil {
		return errors.New("the repository has no system image")
	}

	layout, open, err := r.OpenImage(ctx, newest.ID)
	if err != nil {
		return err
	}

	say("Newest image: %s of %s, disk of %.1f GB, %.1f GB used, %d partitions", newest.Start.Local().Format("2006-01-02 15:04"), newest.Host,
		float64(layout.Size)/gb, float64(layout.Used())/gb, len(layout.Partitions))

	return download(ctx, layout, open)
}

// nowhere stands in for a disk.
type nowhere struct{}

func (nowhere) WriteAt(b []byte, _ int64) (int, error) { return len(b), nil }

var (
	errEnough  = errors.New("enough")
	errSkipped = errors.New("skipped")
)

func download(ctx context.Context, layout *image.Layout, open image.Opener) error {
	say("Reading part of it, without keeping it (up to %d MB or %.0f s)", downloadLimit/mb, downloadTime.Seconds())

	// As the real program would: there is no page file to fall back on.
	debug.SetMemoryLimit(1 * gb)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	timer := time.AfterFunc(downloadTime, func() { cancel(errEnough) })
	defer timer.Stop()

	var done atomic.Int64

	_, free := memory()
	least := free
	stop, stopped := make(chan struct{}), make(chan struct{})

	go func() {
		defer close(stopped)

		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()

		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				_, f := memory()
				least = min(least, f)

				fmt.Printf("\r  %d MB ", done.Load()/mb)
			}
		}
	}()

	start := time.Now()
	err := layout.Restore(ctx, nowhere{}, layout.Size, false, open, func(n int64) {
		if done.Add(n) >= downloadLimit {
			cancel(errEnough)
		}
	})
	took := time.Since(start)

	close(stop)
	<-stopped
	fmt.Print("\r")

	n := done.Load()
	say("Read %d MB in %.0f s: %.0f MB/s. Memory in use grew by at most %d MB; least free was %d MB",
		n/mb, took.Seconds(), float64(n)/mb/took.Seconds(), int64(free-least)/mb, least/mb)

	if err != nil && !errors.Is(err, errEnough) {
		return err
	}

	if n == 0 {
		return errors.New("nothing was read")
	}

	return nil
}

func disk(n int, force bool) error {
	disks, err := image.Disks()
	if err != nil {
		say("  other disks: %v", err)
	}

	for _, d := range disks {
		say("%s", describe(d))
	}

	if n < 0 {
		say("Only a blank disk is accepted. To use one that holds data, start the program with -disk NUMBER -force.")

		if n, err = strconv.Atoi(ask("Number of the blank disk to test, or Enter to skip", "")); err != nil {
			return errSkipped
		}
	}

	i := slices.IndexFunc(disks, func(d image.Disk) bool { return d.Number == n })
	if i < 0 {
		return fmt.Errorf("there is no disk %d", n)
	}

	verb, openDisk := "WRITE", image.OpenBlank

	if force {
		verb, openDisk = "ERASE", image.OpenAny

		contents, err := image.Contents(n)
		if err != nil {
			say("  its drives could not be listed: %v", err)
		}

		say("Drives on it: %s", strings.Join(append(contents, "end of list"), "; "))
		say("ALL DATA ON THIS DISK WILL BE LOST: %s", describe(disks[i]))
	} else {
		say("Test data will be written to, and then removed from: %s", describe(disks[i]))
	}

	if want := fmt.Sprintf("%s %d", verb, n); ask("Type "+want+" to go on", "") != want {
		return errSkipped
	}

	t, err := openDisk(n)
	if err != nil {
		return err
	}
	defer t.Close() //nolint:errcheck

	const part = diskBlocks * diskBlock

	if t.Size < 4*part {
		return errors.New("the disk is too small for this test")
	}

	last := (t.Size - part) / diskBlock * diskBlock
	places := []int64{0, last / 2 / diskBlock * diskBlock, last}
	data := make([]byte, part)

	if _, err := rand.Read(data); err != nil {
		return err
	}

	write := func(b []byte) error {
		for _, p := range places {
			for at := 0; at < part; at += diskBlock {
				if _, err := t.WriteAt(b[at:at+diskBlock], p+int64(at)); err != nil {
					return fmt.Errorf("write at %d: %w", p+int64(at), err)
				}
			}
		}

		return t.Flush()
	}

	compare := func(b []byte) error {
		got := make([]byte, diskBlock)

		for _, p := range places {
			for at := 0; at < part; at += diskBlock {
				if _, err := t.ReadAt(got, p+int64(at)); err != nil {
					return fmt.Errorf("read at %d: %w", p+int64(at), err)
				}

				if !bytes.Equal(got, b[at:at+diskBlock]) {
					return fmt.Errorf("the disk returned different data at %d", p+int64(at))
				}
			}
		}

		return nil
	}

	start := time.Now()
	err = write(data)
	took := time.Since(start)

	if err == nil {
		say("Wrote %d MB at %.0f MB/s", 3*part/mb, 3*part/mb/took.Seconds())
		err = compare(data)
	}

	if err == nil {
		say("Read back the same data")
	}

	empty := make([]byte, part)
	clean := write(empty)

	if clean == nil {
		clean = compare(empty)
	}

	if clean == nil {
		say("Removed the test data")
	}

	return errors.Join(err, clean)
}

// upload saves the report next to the repository's folder.
func upload(dst repo.SFTP) (string, error) {
	auth := ssh.Password(dst.Password)

	if dst.KeyFile != "" {
		pem, err := os.ReadFile(dst.KeyFile)
		if err != nil {
			return "", err
		}

		signer, err := ssh.ParsePrivateKey(pem)
		if err != nil {
			return "", err
		}

		auth = ssh.PublicKeys(signer)
	}

	c, err := ssh.Dial("tcp", net.JoinHostPort(dst.Host, strconv.Itoa(dst.Port)), &ssh.ClientConfig{
		User: dst.User, Auth: []ssh.AuthMethod{auth}, Timeout: 15 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			for _, k := range dst.HostKeys {
				if k == strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) {
					return nil
				}
			}

			return repo.ErrHostKeyMismatch
		},
	})
	if err != nil {
		return "", err
	}
	defer c.Close() //nolint:errcheck

	s, err := sftp.NewClient(c)
	if err != nil {
		return "", err
	}
	defer s.Close() //nolint:errcheck

	name := path.Join(path.Dir(dst.Path), "probe-"+time.Now().Format("20060102-150405")+".txt")

	f, err := s.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return "", err
	}

	_, err = io.Copy(f, bytes.NewReader(report.Bytes()))

	return name, errors.Join(err, f.Close())
}
