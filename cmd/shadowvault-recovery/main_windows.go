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
	say("Nothing is written before you confirm it.\n")
	say("Enter accepts the answer in [brackets]. Type < to go back to the previous")
	say("question. Ctrl+C stops the program.")

	if !installer() {
		say("\nThis is a running Windows. Its own disk cannot be restored from here; for that,")
		say("start the computer from Windows installation media.")
	}

	title("Network")

	if err := network(ctx); err != nil {
		return err
	}

	var in signIn

	for {
		r, err := in.open(ctx)
		if err != nil {
			return err
		}

		err = recoverImage(ctx, r, number, force)
		r.Close(context.WithoutCancel(ctx)) //nolint:errcheck // it was only read

		if err == nil {
			break
		}

		if !errors.Is(err, errBack) {
			return err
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

// recoverImage returns errBack to use another repository.
func recoverImage(ctx context.Context, r *repo.Repo, number int, force bool) error {
	for {
		snap, layout, open, err := chooseImage(ctx, r)
		if err != nil {
			return err
		}

		if err := restore(ctx, snap, layout, open, number, force); !errors.Is(err, errBack) {
			return err
		}
	}
}

// ---- Image ------------------------------------------------------------------

const shownImages = 10

func chooseImage(ctx context.Context, r *repo.Repo) (snap repo.Snapshot, layout *image.Layout, open image.Opener, err error) {
	title("System image")

	all, err := r.Snapshots(ctx)
	for err != nil {
		if ctx.Err() != nil {
			return snap, nil, nil, err
		}

		say("The list of images could not be read: %v", err)

		again, e := confirm("Try again?")
		if e != nil {
			return snap, nil, nil, e
		}

		if !again {
			return snap, nil, nil, errBack
		}

		all, err = r.Snapshots(ctx)
	}

	all = slices.DeleteFunc(all, func(s repo.Snapshot) bool { return !s.Image })
	if len(all) == 0 {
		say("Signing in worked, but this repository holds no system images. Backups of files")
		say("are restored with the ShadowVault app, after installing Windows.")
		say("\nChoose another repository, or press Ctrl+C to stop.")

		return snap, nil, nil, errBack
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

		if layout, open, err = r.OpenImage(ctx, snap.ID); err == nil || ctx.Err() != nil {
			return snap, layout, open, err
		}

		say("This image could not be read: %v\n", err)
	}
}

// ---- Disk -------------------------------------------------------------------

// restore asks for a disk and writes the image to it, until that worked.
func restore(ctx context.Context, snap repo.Snapshot, layout *image.Layout, open image.Opener, number int, force bool) error {
	for {
		d, forced, err := chooseDisk(layout, number, force)
		if err != nil {
			return err
		}

		number, force = -1, false // asked for from now on

		say("\nImage:  %s of %s", snap.Start.Local().Format("2006-01-02 15:04"), snap.Host)
		say("Disk:   %s", describe(d))
		say("\nEVERYTHING ON THIS DISK WILL BE LOST.")

		want := fmt.Sprintf("ERASE %d", d.Number)

		_, err = choose("Type "+want+" to start, or < to choose another disk", "", func(s string) error {
			if s != want {
				return fmt.Errorf("nothing was written. Type exactly %s, in capitals, or <", want)
			}

			return nil
		})
		if errors.Is(err, errBack) {
			continue
		}

		if err != nil {
			return err
		}

		if err = write(ctx, layout, open, d.Number, forced); err == nil || ctx.Err() != nil {
			return err
		}

		say("\nNot restored: %v", err)

		if again, err := confirm("Try again?"); err != nil || !again {
			return errors.Join(err, errQuit)
		}
	}
}

// chooseDisk starts with the disk that the program was started with, if any.
func chooseDisk(layout *image.Layout, number int, force bool) (d image.Disk, forced bool, err error) {
	title("Disk")
	say("The image is of a disk of %.1f GB with %d partitions.\n", gigabytes(layout.Size), len(layout.Partitions))

	disks := listDisks(layout)

	pick := func(number int, force bool) (d image.Disk, err error) {
		i := slices.IndexFunc(disks, func(d image.Disk) bool { return d.Number == number })
		if i < 0 {
			return d, fmt.Errorf("there is no disk %d in the list", number)
		}

		d = disks[i]

		if err := layout.Fits(d.Size, d.SectorSize); err != nil {
			return d, fmt.Errorf("disk %d cannot be used: %w", number, err)
		}

		if !blank(d) && !force {
			return d, fmt.Errorf("disk %d holds data. If you are sure that it can be erased, type FORCE %d", number, number)
		}

		return d, nil
	}

	if number >= 0 {
		if d, err = pick(number, force); err == nil {
			return d, force, nil
		}

		say("\n%v", err)
	}

	for {
		s, err := choose("\nNumber of the disk to restore to (L lists again, D loads a driver)", "", func(s string) (err error) {
			if strings.EqualFold(s, "l") || strings.EqualFold(s, "d") {
				return nil
			}

			n, force, err := diskAnswer(s)
			if err == nil {
				d, err = pick(n, force)
				forced = force
			}

			return err
		})
		if err != nil {
			return d, false, err
		}

		switch strings.ToLower(s) {
		case "d":
			if err := loadDriver(); err != nil && !errors.Is(err, errBack) {
				return d, false, err
			}

			fallthrough
		case "l":
			disks = listDisks(layout)
		default:
			return d, forced, nil
		}
	}
}

// diskAnswer reads "1", or "FORCE 1" for a disk that holds data.
func diskAnswer(s string) (number int, force bool, err error) {
	fields := strings.Fields(s)
	if len(fields) == 2 && strings.EqualFold(fields[0], "force") {
		force, fields = true, fields[1:]
	}

	if len(fields) == 1 {
		if n, err := strconv.Atoi(fields[0]); err == nil && n >= 0 {
			return n, force, nil
		}
	}

	return 0, false, errors.New("type the number of a disk in the list")
}

func write(ctx context.Context, layout *image.Layout, open image.Opener, number int, force bool) error {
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

func listDisks(layout *image.Layout) []image.Disk {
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

	return disks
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
