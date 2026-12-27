// Command gui is the ShadowVault window and tray icon. It holds no secrets and
// does no work itself: everything goes through the service.
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"shadowvault/internal/config"
	"shadowvault/internal/control"
	"shadowvault/internal/ipc"
)

//go:embed assets
var assets embed.FS

var (
	//go:embed icons/ok.png
	iconOK []byte
	//go:embed icons/busy.png
	iconBusy []byte
	//go:embed icons/error.png
	iconError []byte
	//go:embed icons/off.png
	iconOff []byte
)

func main() {
	hidden := flag.Bool("tray", false, "start with only the tray icon")
	autostart := flag.Bool("autostart", false, "show the tray icon at sign-in from now on, and exit; used by the installer")
	flag.Parse()

	if *autostart {
		if err := (&Backend{}).SetAutostart(true); err != nil {
			log.Fatal(err)
		}

		return
	}

	if err := run(*hidden); err != nil {
		log.Fatal(err)
	}
}

func run(hidden bool) error {
	pages, err := fs.Sub(assets, "assets")
	if err != nil {
		return err
	}

	// WebView2 gives up administrator rights for the browser, which therefore
	// cannot use the protected settings folder.
	local, err := os.UserCacheDir()
	if err != nil {
		return err
	}

	var window *application.WebviewWindow

	show := func() {
		if window.IsMinimised() {
			window.UnMinimise()
		}

		window.Show()
		window.Focus()
	}

	notifier := notifications.New()
	backend := &Backend{}

	app := application.New(application.Options{
		Name:     "ShadowVault",
		Icon:     iconOK,
		Services: []application.Service{application.NewService(backend), application.NewService(notifier)},
		Assets:   application.AssetOptions{Handler: application.BundledAssetFileServer(pages)},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID:               config.ServiceName() + "-gui",
			OnSecondInstanceLaunch: func(application.SecondInstanceData) { show() },
		},
		Windows: application.WindowsOptions{
			WebviewUserDataPath: filepath.Join(local, "ShadowVault"),
			// The window is hidden, not closed, but this keeps the tray icon in
			// any case.
			DisableQuitOnLastWindowClosed: true,
		},
	})

	backend.app = app

	window = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:     "ShadowVault",
		Width:     980,
		Height:    680,
		MinWidth:  720,
		MinHeight: 480,
		Hidden:    hidden,
		URL:       "/",
	})
	window.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		window.Hide()
		e.Cancel()
	})

	menu := app.NewMenu()
	menu.Add("Open ShadowVault").OnClick(func(*application.Context) { show() })
	menu.AddSeparator()
	menu.Add("Quit (backups keep running)").OnClick(func(*application.Context) { app.Quit() })

	tray := app.SystemTray.New()
	tray.SetIcon(iconOff)
	tray.SetTooltip("ShadowVault")
	tray.SetMenu(menu)
	tray.OnClick(show)

	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		go watch(ctx, tray, func(title, body string) {
			err := notifier.SendNotification(notifications.NotificationOptions{ID: title, Title: title, Body: body})
			if err != nil {
				log.Print(err)
			}
		})
	})
	notifier.OnNotificationResponse(func(notifications.NotificationResult) { show() })

	return app.Run()
}

// watch keeps the tray icon up to date and tells the user about failures.
func watch(ctx context.Context, tray *application.SystemTray, notify func(title, body string)) {
	var (
		last  summary
		known = map[string]time.Time{} // when each job's last known run ended
		first = true
	)

	for {
		var st control.Status

		short, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := ipc.Call(short, ipc.Status, nil, &st)

		cancel()

		if ctx.Err() != nil {
			return
		}

		if now := summarize(st, err); now != last {
			last = now
			tray.SetIcon(now.icon())
			tray.SetTooltip(now.text)
		}

		if err == nil {
			for _, m := range newFailures(st, known) {
				// Old news does not deserve a message at every start.
				if !first {
					notify(m.title, m.body)
				}
			}

			first = false
		}

		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
			return
		}
	}
}

type level int

const (
	off level = iota
	fine
	busy
	failing
)

type summary struct {
	level level
	text  string
}

func (s summary) icon() []byte {
	return map[level][]byte{off: iconOff, fine: iconOK, busy: iconBusy, failing: iconError}[s.level]
}

// summarize condenses the status into an icon and a line of text.
func summarize(st control.Status, err error) summary {
	if err != nil {
		return summary{failing, "ShadowVault: the backup service is not running"}
	}

	if st.Destination == nil {
		return summary{off, "ShadowVault: not set up yet"}
	}

	for _, j := range st.Jobs {
		if st.Running != nil && st.Running.JobID == j.ID {
			return summary{busy, "ShadowVault: backing up " + j.Name}
		}
	}

	if st.Restore != nil && st.Restore.Running {
		return summary{busy, "ShadowVault: restoring"}
	}

	var last time.Time

	for _, j := range st.Jobs {
		if j.State.Failures > 0 {
			return summary{failing, fmt.Sprintf("ShadowVault: %s could not be backed up", j.Name)}
		}

		if j.State.LastSuccess.After(last) {
			last = j.State.LastSuccess
		}
	}

	switch {
	case !st.HasPassword:
		return summary{failing, "ShadowVault: the repository password is missing"}
	case len(st.Jobs) == 0:
		return summary{off, "ShadowVault: no backups set up"}
	case last.IsZero():
		return summary{fine, "ShadowVault: nothing backed up yet"}
	default:
		return summary{fine, "ShadowVault: last backup " + last.Local().Format("Mon 2 Jan 15:04")}
	}
}

type message struct{ title, body string }

// newFailures returns messages about jobs that started failing since known was
// last updated. Repeated attempts of a failing job are not news.
func newFailures(st control.Status, known map[string]time.Time) (out []message) {
	for _, j := range st.Jobs {
		seen, ended := known[j.ID], j.State.LastEnd
		known[j.ID] = ended

		if !ended.Equal(seen) && j.State.Failures == 1 {
			out = append(out, message{"Backup failed: " + j.Name, j.State.Error})
		}
	}

	return out
}
