package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"shadowvault/internal/agent"
	"shadowvault/internal/config"
	"shadowvault/internal/image"
	"shadowvault/internal/ipc"
	"shadowvault/internal/schedule"
)

// informService hands a new repository's password to the service if it runs.
func informService(ctx context.Context, password string) {
	err := ipc.Call(ctx, ipc.SetPassword, password, nil)

	switch {
	case err == nil:
		fmt.Println("The service can now run scheduled backups.")
	case errors.Is(err, ipc.ErrNotRunning): // may never be wanted
	default:
		fmt.Printf("The service could not store the password: %v\nRun \"shadowvault password\" to try again.\n", err)
	}
}

func givePassword(ctx context.Context, args []string) error {
	if _, err := parse(flag.NewFlagSet("password", flag.ContinueOnError), args); err != nil {
		return err
	}

	password, err := readPassword(false)
	if err != nil {
		return err
	}

	if err := ipc.Call(ctx, ipc.SetPassword, password, nil); err != nil {
		return err
	}

	fmt.Println("The service can now run scheduled backups.")

	return nil
}

func serviceStatus(ctx context.Context) (st agent.Status, err error) {
	return st, ipc.Call(ctx, ipc.Status, nil, &st)
}

func findJob(st agent.Status, name string) (config.Job, bool) {
	for _, j := range st.Jobs {
		if strings.EqualFold(j.Name, name) {
			return j.Job, true
		}
	}

	return config.Job{}, false
}

func saveJob(ctx context.Context, args []string) error {
	var (
		s     schedule.Schedule
		paths []string
	)

	fs := flag.NewFlagSet("job", flag.ContinueOnError)
	fs.Func("path", "file or folder to back up; repeat for more", func(p string) error {
		abs, err := filepath.Abs(p)
		paths = append(paths, abs)

		return err
	})
	fs.BoolFunc("system-image", "back up the whole disk that Windows starts from (experimental)", func(string) error {
		paths = append(paths, image.System)
		return nil
	})
	fs.IntVar(&s.EveryHours, "every", 0, "run every so many hours: 1, 2, 3, 4, 6, 8, 12 or 24")
	fs.StringVar(&s.At, "at", "", "run at this time of day, such as 02:30")
	fs.Func("days", "with -at, only on these days, such as mon,wed,fri", func(text string) (err error) {
		s.Days, err = schedule.ParseDays(text)
		return err
	})

	pos, err := parse(fs, args, "name")
	if err != nil {
		return err
	}

	st, err := serviceStatus(ctx)
	if err != nil {
		return err
	}

	j, _ := findJob(st, pos[0]) // a new job if there is none
	j.Name, j.Paths, j.Schedule = pos[0], paths, s

	if err := ipc.Call(ctx, ipc.SaveJob, j, &j); err != nil {
		return err
	}

	fmt.Printf("Saved %s: %s\n", j.Name, j.Schedule)

	return nil
}

// jobCommand sends a request about the job named in the arguments.
func jobCommand(ctx context.Context, command, method string, args []string) (string, error) {
	pos, err := parse(flag.NewFlagSet(command, flag.ContinueOnError), args, "name")
	if err != nil {
		return "", err
	}

	st, err := serviceStatus(ctx)
	if err != nil {
		return "", err
	}

	j, ok := findJob(st, pos[0])
	if !ok {
		return "", fmt.Errorf("there is no job named %s", pos[0])
	}

	return j.Name, ipc.Call(ctx, method, j.ID, nil)
}

func deleteJob(ctx context.Context, args []string) error {
	name, err := jobCommand(ctx, "job-delete", ipc.DeleteJob, args)
	if err == nil {
		fmt.Println("Deleted", name+". Its snapshots are kept.")
	}

	return err
}

func runJob(ctx context.Context, args []string) error {
	name, err := jobCommand(ctx, "run", ipc.RunJob, args)
	if err == nil {
		fmt.Println("Requested", name+". \"shadowvault status\" shows its progress.")
	}

	return err
}

func cancelJob(ctx context.Context, args []string) error {
	if _, err := parse(flag.NewFlagSet("cancel", flag.ContinueOnError), args); err != nil {
		return err
	}

	if err := ipc.Call(ctx, ipc.Cancel, nil, nil); err != nil {
		return err
	}

	fmt.Println("Cancelling.")

	return nil
}

func status(ctx context.Context, args []string) error {
	if _, err := parse(flag.NewFlagSet("status", flag.ContinueOnError), args); err != nil {
		return err
	}

	st, err := serviceStatus(ctx)
	if err != nil {
		return err
	}

	if len(st.Jobs) == 0 {
		fmt.Println("No scheduled backups.")
	}

	for _, j := range st.Jobs {
		fmt.Printf("%s: %s\n", j.Name, j.Schedule)

		for _, p := range j.Paths {
			fmt.Println("  path:        ", p)
		}

		fmt.Println("  last success:", when(j.State.LastSuccess))

		if j.State.Error != "" {
			fmt.Printf("  last run:     %s, %s\n", when(j.State.LastEnd), j.State.Error)
		} else if j.State.Skipped > 0 {
			fmt.Printf("  skipped:      %d items; see \"shadowvault snapshots -skipped\"\n", j.State.Skipped)
		}

		switch r := st.Running; {
		case r != nil && r.JobID == j.ID:
			fmt.Printf("  running:      %s (%d files, %s read, %s uploaded)\n", r.Activity, r.Progress.Files, size(r.Progress.Bytes), size(r.Progress.Uploaded))
		case j.Next.IsZero(): // the schedule says so
		case j.Next.Before(time.Now()):
			fmt.Println("  next:         soon")
		default:
			fmt.Println("  next:        ", when(j.Next))
		}
	}

	if st.PruneError != "" {
		fmt.Println("Removing old snapshots failed:", st.PruneError)
	}

	return nil
}

func when(t time.Time) string {
	if t.IsZero() {
		return "never"
	}

	return t.Local().Format("2006-01-02 15:04:05")
}
