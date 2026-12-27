// Command shadowvaultd is the Windows service that runs backup jobs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"

	"shadowvault/internal/agent"
	"shadowvault/internal/config"
	"shadowvault/internal/control"
	"shadowvault/internal/ipc"
)

const usage = `Usage: shadowvaultd <command>

  install    install the service, set it to start with Windows, and start it
  uninstall  stop and remove the service; settings and backups are kept
  start      start the service
  stop       stop the service, interrupting a running backup
  busy       tell whether a backup or restore is running: exit code 4 if so
  run        run in this window instead, for troubleshooting
`

// stopTimeout is how long a stopping service waits for a backup to end cleanly.
// Ending it by force is safe too, but leaves a shadow copy for some minutes.
const stopTimeout = 30 * time.Second

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}

	commands := map[string]func([]string) error{
		"install":   func([]string) error { return install() },
		"uninstall": func([]string) error { return uninstall() },
		"start":     func([]string) error { return withService(start) },
		"stop":      func([]string) error { return withService(stop) },
		"busy":      func([]string) error { return busy() },
		"run":       run,
	}

	cmd, ok := commands[os.Args[1]]
	if !ok {
		fmt.Print(usage)
		os.Exit(2)
	}

	if err := cmd(os.Args[2:]); errors.Is(err, errBusy) {
		fmt.Println(err)
		os.Exit(4)
	} else if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			err = fmt.Errorf("%w; run as administrator", err)
		}

		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func install() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}

	// Anyone who can replace the program can take over the computer with it.
	if pf := os.Getenv("ProgramFiles"); !strings.HasPrefix(strings.ToLower(exe), strings.ToLower(pf)+`\`) {
		fmt.Printf("Warning: %s is outside %s. Make sure only administrators can change it.\n", exe, pf)
	}

	home, err := config.Dir()
	if err != nil {
		return err
	}

	if err := config.Protect(); err != nil {
		return err
	}

	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect() //nolint:errcheck

	name := config.ServiceName()

	s, err := m.CreateService(name, exe, mgr.Config{
		StartType:   mgr.StartAutomatic,
		DisplayName: "ShadowVault Backup",
		Description: "Runs scheduled ShadowVault backups. If it is stopped, nothing is backed up.",
	}, "run", "-name", name, "-home", home)
	if err != nil {
		return fmt.Errorf("install the service: %w", err)
	}
	defer s.Close() //nolint:errcheck

	// Applies when the service crashes, not when it is stopped.
	err = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: time.Minute},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Minute},
	}, uint32((24 * time.Hour).Seconds()))
	if err != nil {
		return errors.Join(fmt.Errorf("set up restarts: %w", err), s.Delete())
	}

	eventlog.Remove(name) //nolint:errcheck // left by an incomplete uninstall

	if err := eventlog.InstallAsEventCreate(name, eventlog.Error|eventlog.Warning|eventlog.Info); err != nil {
		return errors.Join(fmt.Errorf("set up the event log: %w", err), s.Delete())
	}

	if err := start(s); err != nil {
		return fmt.Errorf("installed, but not started: %w", err)
	}

	fmt.Println("Installed and started.")

	return nil
}

func uninstall() error {
	err := withService(func(s *mgr.Service) error {
		if err := stop(s); err != nil {
			return err
		}

		return s.Delete()
	})
	if err != nil {
		return err
	}

	eventlog.Remove(config.ServiceName()) //nolint:errcheck // only means events lose their formatting

	home, err := config.Dir()
	if err != nil {
		return err
	}

	fmt.Println("Removed. Settings are still in", home)

	return nil
}

var errBusy = errors.New("a backup or restore is running")

// busy is for the installer, which asks before interrupting anything.
func busy() error {
	state, err := ipc.ServiceState()
	if err != nil {
		return err
	}

	if state == ipc.Running {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var st control.Status
		if err := ipc.Call(ctx, ipc.Status, nil, &st); err != nil {
			return err
		}

		if st.Running != nil || st.Restore != nil && st.Restore.Running {
			return errBusy
		}
	}

	fmt.Println("Nothing is running.")

	return nil
}

func withService(f func(*mgr.Service) error) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect() //nolint:errcheck

	s, err := m.OpenService(config.ServiceName())
	if err != nil {
		return err
	}
	defer s.Close() //nolint:errcheck

	return f(s)
}

func start(s *mgr.Service) error {
	if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return err
	}

	return wait(s, svc.Running)
}

func stop(s *mgr.Service) error {
	if _, err := s.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return err
	}

	return wait(s, svc.Stopped)
}

func wait(s *mgr.Service, want svc.State) error {
	for deadline := time.Now().Add(stopTimeout + 15*time.Second); ; time.Sleep(200 * time.Millisecond) {
		st, err := s.Query()
		if err != nil {
			return err
		}

		if st.State == want {
			return nil
		}

		if want == svc.Running && st.State == svc.Stopped {
			return errors.New("the service stopped right away; see the log file or the Windows event log")
		}

		if time.Now().After(deadline) {
			return errors.New("the service did not react in time")
		}
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	name := fs.String("name", config.ServiceName(), "service name")
	home := fs.String("home", "", "settings folder")
	fs.Parse(args) //nolint:errcheck // exits

	// The service manager passes no environment, and the packages read these.
	if err := os.Setenv("SHADOWVAULT_SERVICE", *name); err != nil {
		return err
	}

	if *home != "" {
		if err := os.Setenv("SHADOWVAULT_HOME", *home); err != nil {
			return err
		}
	}

	isService, err := svc.IsWindowsService()
	if err != nil {
		return err
	}

	if isService {
		return svc.Run(*name, handler{})
	}

	if err := config.Protect(); err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	return serve(ctx, slog.New(slog.NewTextHandler(os.Stderr, nil)))
}

// handler connects serve to the Windows service manager.
type handler struct{}

func (handler) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}

	log, closeLog, err := serviceLog()
	if err != nil {
		return true, 1
	}
	defer closeLog()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- serve(ctx, log) }()

	const accepts = svc.AcceptStop | svc.AcceptShutdown

	status <- svc.Status{State: svc.Running, Accepts: accepts}

	for {
		select {
		case err := <-done:
			log.Error("the service cannot run", "error", err)
			return true, 2
		case r := <-requests:
			switch r.Cmd {
			case svc.Interrogate:
				status <- r.CurrentStatus
			case svc.Stop, svc.Shutdown:
				log.Info("stopping")
				cancel()

				deadline := time.After(stopTimeout)

				for checkpoint := uint32(1); ; checkpoint++ {
					status <- svc.Status{State: svc.StopPending, CheckPoint: checkpoint, WaitHint: 5000}

					select {
					case <-done:
						log.Info("stopped")
						return false, 0
					case <-deadline:
						log.Warn("stopped without waiting for the backup to end")
						return false, 0
					case <-time.After(time.Second):
					}
				}
			}
		}
	}
}

func serviceLog() (*slog.Logger, func(), error) {
	home, err := config.Dir()
	if err != nil {
		return nil, nil, err
	}

	events, err := eventlog.Open(config.ServiceName())
	if err != nil {
		return nil, nil, err
	}

	if err := config.Protect(); err != nil {
		events.Error(1, "cannot use the settings folder: "+err.Error()) //nolint:errcheck
		return nil, nil, err
	}

	file, err := openLog(filepath.Join(home, "logs", "service.log"), maxLogSize)
	if err != nil {
		events.Error(1, "cannot write the log file: "+err.Error()) //nolint:errcheck
		return nil, nil, err
	}

	closeAll := func() { file.Close(); events.Close() } //nolint:errcheck

	return slog.New(eventHandler{slog.NewTextHandler(file, nil), events}), closeAll, nil
}

// serve runs jobs and answers requests until ctx ends.
func serve(ctx context.Context, log *slog.Logger) error {
	a, err := agent.New(log, control.OpenForJobs, func() { os.Exit(3) })
	if err != nil {
		return err
	}

	c := control.New(ctx, a, log)

	l, err := ipc.Listen()
	if err != nil {
		return err
	}

	log.Info("started")

	var wg sync.WaitGroup

	wg.Go(func() {
		ipc.Serve(ctx, l, c.Handle)
	})
	a.Run(ctx)
	wg.Wait()
	c.Close()

	return nil
}
