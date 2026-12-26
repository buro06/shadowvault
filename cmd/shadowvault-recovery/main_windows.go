// Command shadowvault-recovery restores a system image to a disk. It is made to
// run from Windows installation media, where there is no graphical interface.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"shadowvault/internal/image"
	"shadowvault/internal/repo"
)

func main() {
	number := flag.Int("disk", -1, "`number` of the disk to restore to, instead of being asked")
	force := flag.Bool("force", false, "with -disk: accept a disk that holds data, ALL OF WHICH IS LOST")

	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: shadowvault-recovery [-disk number [-force]]")
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() > 0 || *force && *number < 0 {
		fmt.Fprintln(os.Stderr, "-force needs -disk and the disk's number")
		flag.Usage()
		os.Exit(2)
	}

	// No boxes about empty card readers.
	windows.SetErrorMode(windows.SEM_FAILCRITICALERRORS)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, *number, *force)

	stop()

	switch {
	case err == nil:
	case errors.Is(err, errQuit), errors.Is(err, context.Canceled):
		say("\nStopped.")
		os.Exit(1)
	default:
		say("\nError: %v", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, number int, force bool) error {
	say("ShadowVault recovery\n")
	say("This replaces everything on a disk by a system image from your backups.")
	say("Nothing is written before you confirm it. Ctrl+C stops the program.")

	if !installer() {
		say("\nThis is a running Windows. Its own disk cannot be restored from here; for that,")
		say("start the computer from Windows installation media.")
	}

	title("Network")

	if err := network(ctx); err != nil {
		return err
	}

	r, err := signIn(ctx)
	if err != nil {
		return err
	}
	defer r.Close(context.WithoutCancel(ctx)) //nolint:errcheck // it was only read

	snap, layout, open, err := chooseImage(ctx, r)
	if err != nil {
		return err
	}

	for {
		err := restore(ctx, snap, layout, open, number, force)
		if err == nil {
			break
		}

		if ctx.Err() != nil || errors.Is(err, errQuit) {
			return err
		}

		say("\nNot restored: %v", err)

		if yes, err := confirm("Try again?"); err != nil || !yes {
			return errors.Join(err, errQuit)
		}
	}

	say("\nDONE. The disk holds the image, and reading it back found no differences.")
	say("If the disk was encrypted with BitLocker, it no longer is; turn that on again in Windows.")

	if !installer() {
		return nil
	}

	say("\nRemove the installation media.")

	if yes, err := confirm("Restart the computer now?"); err != nil || !yes {
		return nil //nolint:nilerr // all is done
	}

	return exec.Command("wpeutil", "reboot").Run()
}

// ---- Sign in ----------------------------------------------------------------

func signIn(ctx context.Context) (*repo.Repo, error) {
	for {
		title("Backup server")

		dst, password, err := credentials(ctx)
		if err == nil {
			say("\nConnecting to %s...", dst.Host)

			var r *repo.Repo
			if r, err = repo.OpenOnce(ctx, dst, password); err == nil {
				return r, nil
			}
		}

		if ctx.Err() != nil || errors.Is(err, errQuit) {
			return nil, err
		}

		say("\nThat did not work: %v", err)

		if errors.Is(err, repo.ErrHostKeyMismatch) {
			say("The server is not the one that the recovery file was made for, or its keys were changed.")
		}
	}
}

func credentials(ctx context.Context) (dst repo.SFTP, password string, err error) {
	files := recoveryFiles()

	say("1. Use a recovery file")
	say("2. Type the server's details")

	preset := "1"
	if len(files) == 0 {
		preset = "2"
	}

	way, err := choose("Your choice", preset, func(s string) error {
		if s != "1" && s != "2" {
			return errors.New("type 1 or 2")
		}

		return nil
	})
	if err != nil {
		return dst, "", err
	}

	if way == "1" {
		return fromFile(files)
	}

	return typed(ctx)
}

// recoveryFiles looks at the top of every drive and next to the program.
func recoveryFiles() (found []string) {
	folders := []string{}
	for d := 'A'; d <= 'Z'; d++ {
		folders = append(folders, string(d)+`:\`)
	}

	if exe, err := os.Executable(); err == nil && !slices.Contains(folders, filepath.Dir(exe)) {
		folders = append(folders, filepath.Dir(exe))
	}

	for _, f := range folders {
		entries, err := os.ReadDir(f)
		if err != nil {
			continue
		}

		for _, e := range entries {
			if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), repo.RecoveryExt) {
				found = append(found, filepath.Join(f, e.Name()))
			}
		}
	}

	return found
}

func fromFile(files []string) (dst repo.SFTP, password string, err error) {
	for i, f := range files {
		say("  %d. %s", i+1, f)
	}

	preset := ""
	if len(files) > 0 {
		preset = "1"
	}

	name, err := choose("Number of the recovery file, or its full name", preset, func(s string) error {
		if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= len(files) {
			return nil
		}

		_, err := os.Stat(s)

		return err
	})
	if err != nil {
		return dst, "", err
	}

	if n, err := strconv.Atoi(name); err == nil && n >= 1 && n <= len(files) {
		name = files[n-1]
	}

	data, err := os.ReadFile(name)
	if err != nil {
		return dst, "", err
	}

	for {
		if password, err = secret("Repository password"); err != nil {
			return dst, "", err
		}

		dst, err = repo.ReadRecoveryFile(data, password)
		if !errors.Is(err, repo.ErrWrongPassword) {
			return dst, password, err
		}

		say("  %v", err)
	}
}

func typed(ctx context.Context) (dst repo.SFTP, password string, err error) {
	if dst.Host, err = choose("Server name or address", "", required); err != nil {
		return dst, "", err
	}

	port, err := choose("Port", "22", func(s string) error {
		if n, err := strconv.Atoi(s); err != nil || n < 1 || n > 65535 {
			return errors.New("type a number from 1 to 65535")
		}

		return nil
	})
	if err != nil {
		return dst, "", err
	}

	dst.Port, _ = strconv.Atoi(port) //nolint:errcheck // checked above

	keys, err := repo.ScanHostKeys(ctx, dst.Host, dst.Port)
	if err != nil {
		return dst, "", err
	}

	say("\nThe server identifies itself with these keys:")

	for _, k := range keys {
		kind, _, _ := strings.Cut(k.Key, " ")
		say("  %-20s %s", kind, k.Fingerprint)
		dst.HostKeys = append(dst.HostKeys, k.Key)
	}

	say("If they are not your server's, someone may be trying to get your password.")

	trusted, err := confirm("Is this your server?")
	if err != nil {
		return dst, "", err
	}

	if !trusted {
		return dst, "", errors.New("the server was not trusted")
	}

	if dst.User, err = choose("User name on the server", "", required); err != nil {
		return dst, "", err
	}

	if dst.Password, err = secret("SSH password, or only Enter to use a key file"); err != nil {
		return dst, "", err
	}

	if dst.Password == "" {
		if dst.Key, err = keyFile(); err != nil {
			return dst, "", err
		}
	}

	if err := dst.Check(ctx); err != nil {
		return dst, "", err
	}

	if dst.Path, err = choose("Folder of the repository, starting with /", "", func(s string) error {
		if !strings.HasPrefix(s, "/") {
			return errors.New("it must start with /; the app shows it under Settings")
		}

		return nil
	}); err != nil {
		return dst, "", err
	}

	password, err = secret("Repository password")

	return dst, password, err
}

func keyFile() (string, error) {
	name, err := choose(`Private SSH key file, such as E:\id_ed25519`, "", func(s string) error {
		_, err := repo.LoadKey(s, "")
		if errors.Is(err, repo.ErrPassphrase) {
			return nil
		}

		return err
	})
	if err != nil {
		return "", err
	}

	key, err := repo.LoadKey(name, "")

	for errors.Is(err, repo.ErrPassphrase) {
		phrase, e := secret("Passphrase of the key")
		if e != nil {
			return "", e
		}

		if key, err = repo.LoadKey(name, phrase); errors.Is(err, repo.ErrPassphrase) {
			say("  that is not its passphrase")
		}
	}

	return key, err
}

// ---- Image ------------------------------------------------------------------

const shownImages = 10

func chooseImage(ctx context.Context, r *repo.Repo) (snap repo.Snapshot, layout *image.Layout, open image.Opener, err error) {
	title("System image")

	all, err := r.Snapshots(ctx)
	if err != nil {
		return snap, nil, nil, err
	}

	all = slices.DeleteFunc(all, func(s repo.Snapshot) bool { return !s.Image })
	if len(all) == 0 {
		return snap, nil, nil, errors.New("this repository holds no system images. Backups of files are restored with the ShadowVault app, after installing Windows")
	}

	slices.SortFunc(all, func(a, b repo.Snapshot) int { return b.Start.Compare(a.Start) })

	list := func(from, to int) {
		for i, s := range all[from:to] {
			say("  %2d. %s  %s  %.1f GB used", from+i+1, s.Start.Local().Format("2006-01-02 15:04"), s.Host, gigabytes(s.Bytes))
		}
	}

	shown := min(len(all), shownImages)
	list(0, shown)

	question := "Number of the image to restore"
	if shown < len(all) {
		question += fmt.Sprintf(" (A shows all %d)", len(all))
	}

	for {
		s, err := choose(question, "1", func(s string) error {
			if n, err := strconv.Atoi(s); strings.EqualFold(s, "a") || err == nil && n >= 1 && n <= len(all) {
				return nil
			}

			return fmt.Errorf("type a number from 1 to %d", len(all))
		})
		if err != nil {
			return snap, nil, nil, err
		}

		if strings.EqualFold(s, "a") {
			list(shown, len(all))

			shown = len(all)

			continue
		}

		n, _ := strconv.Atoi(s) //nolint:errcheck // checked above
		snap = all[n-1]

		say("\nReading the image's description...")

		layout, open, err = r.OpenImage(ctx, snap.ID)

		return snap, layout, open, err
	}
}

// ---- Disk -------------------------------------------------------------------

func restore(ctx context.Context, snap repo.Snapshot, layout *image.Layout, open image.Opener, number int, force bool) error {
	title("Disk")
	say("The image is of a disk of %.1f GB with %d partitions.\n", gigabytes(layout.Size), len(layout.Partitions))

	disks, err := listDisks(layout)
	if err != nil {
		return err
	}

	find := func(n int) int {
		return slices.IndexFunc(disks, func(d image.Disk) bool { return d.Number == n })
	}

	for number < 0 {
		s, err := choose("\nNumber of the disk to restore to (L lists again, D loads a driver)", "", func(s string) error {
			if n, err := strconv.Atoi(s); strings.EqualFold(s, "l") || strings.EqualFold(s, "d") || err == nil && find(n) >= 0 {
				return nil
			}

			return errors.New("type the number of a disk in the list")
		})
		if err != nil {
			return err
		}

		if n, err := strconv.Atoi(s); err == nil {
			number = n
			break
		}

		if strings.EqualFold(s, "d") {
			if err := loadDriver(); err != nil {
				return err
			}
		}

		if disks, err = listDisks(layout); err != nil {
			return err
		}
	}

	i := find(number)
	if i < 0 {
		return fmt.Errorf("there is no disk %d", number)
	}

	d := disks[i]

	if err := layout.Fits(d.Size, d.SectorSize); err != nil {
		return err
	}

	if !blank(d) && !force {
		return fmt.Errorf("disk %d holds data. To erase it and use it anyway, start the program again with: -disk %d -force", number, number)
	}

	say("\nImage:  %s of %s", snap.Start.Local().Format("2006-01-02 15:04"), snap.Host)
	say("Disk:   %s", describe(d))
	say("\nEVERYTHING ON THIS DISK WILL BE LOST.")

	want := fmt.Sprintf("ERASE %d", number)

	s, err := ask("Type " + want + " to start, or anything else to go back")
	if err != nil {
		return err
	}

	if s != want {
		return errors.New("not confirmed; nothing was written")
	}

	openDisk := image.OpenBlank
	if force {
		openDisk = image.OpenAny
	}

	target, err := openDisk(number)
	if err != nil {
		return err
	}

	title("Restoring")

	p := newProgress()
	err = repo.RestoreToDisk(ctx, layout, open, target, p.update)
	p.stop()

	if err != nil {
		say("\nThe disk was left without partitions.")
		return errors.Join(err, target.Close())
	}

	return target.Close()
}

func blank(d image.Disk) bool { return d.Style == "none" && d.Partitions == 0 }

func listDisks(layout *image.Layout) ([]image.Disk, error) {
	disks, err := image.Disks()
	if len(disks) == 0 {
		say("No disks were found; a storage driver may be missing. %s", errorText(err))
	}

	for _, d := range disks {
		note := ""
		if err := layout.Fits(d.Size, d.SectorSize); err != nil {
			note = "\n          CANNOT BE USED: " + err.Error()
		}

		say("  Disk %d: %s%s", d.Number, describe(d), note)
	}

	return disks, nil
}

func describe(d image.Disk) string {
	s := fmt.Sprintf("%s, %s, %.1f GB, ", d.Name, d.Bus, gigabytes(d.Size))

	if blank(d) {
		return s + "blank"
	}

	s += fmt.Sprintf("HOLDS DATA: %d partitions", d.Partitions)

	if drives, err := image.Contents(d.Number); err == nil && len(drives) > 0 {
		s += ", " + strings.Join(drives, ", ")
	}

	return s
}

// ---- Progress ---------------------------------------------------------------

type progress struct {
	started time.Time // of this phase
	shown   time.Time
	last    repo.RestoreProgress
	updates chan repo.RestoreProgress
	done    chan struct{}
}

func newProgress() *progress {
	p := &progress{started: time.Now(), updates: make(chan repo.RestoreProgress), done: make(chan struct{})}
	go p.show()

	return p
}

func (p *progress) update(r repo.RestoreProgress) { p.updates <- r }

func (p *progress) stop() {
	close(p.updates)
	<-p.done
}

const stalled = 30 * time.Second

func (p *progress) show() {
	defer close(p.done)

	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	moved := time.Now()

	for {
		select {
		case r, ok := <-p.updates:
			if !ok {
				p.line("")
				say("")

				return
			}

			if r.Checking && !p.last.Checking {
				p.last.Bytes = p.last.TotalBytes
				p.line("")
				say("")

				p.started = time.Now()
			}

			p.last, moved = r, time.Now()
		case <-tick.C:
			note := ""
			if d := time.Since(moved); d > stalled {
				note = fmt.Sprintf("  nothing for %s, still trying", d.Round(time.Second))
			}

			p.line(note)
		}
	}
}

func (p *progress) line(note string) {
	what := "Writing "
	if p.last.Checking {
		what = "Checking"
	}

	if p.last.TotalBytes == 0 {
		fmt.Printf("\r%s  starting%-40s", what, note)
		return
	}

	share := min(1, float64(p.last.Bytes)/float64(p.last.TotalBytes))
	took := time.Since(p.started)
	left := ""

	if share > 0.01 && share < 1 {
		left = fmt.Sprintf(", about %s left", time.Duration(float64(took)*(1-share)/share).Round(time.Second))
	}

	text := fmt.Sprintf("%s %3.0f%%  %.1f of %.1f GB, %.0f MB/s%s%s", what, share*100, gigabytes(p.last.Bytes), gigabytes(p.last.TotalBytes),
		float64(p.last.Bytes)/(1<<20)/max(took.Seconds(), 1), left, note)
	fmt.Printf("\r%-78s", text)
}

func gigabytes(n int64) float64 { return float64(n) / (1 << 30) }
