package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func startServer(t *testing.T) string {
	t.Helper()

	name := "shadowvault-test-" + strings.ReplaceAll(t.Name(), "/", "-")
	t.Setenv("SHADOWVAULT_SERVICE", name)

	l, err := Listen()
	if err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		Serve(ctx, l, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
			switch method {
			case "echo":
				return params, nil
			case "wait":
				<-ctx.Done()
				return nil, ctx.Err()
			default:
				return nil, errors.New("unknown " + method)
			}
		})
		close(done)
	}()

	t.Cleanup(func() {
		stop()

		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the server did not stop")
		}
	})

	return pipeName(name)
}

func TestCall(t *testing.T) {
	pipe := startServer(t)
	me := uint32(os.Getpid())
	ctx := t.Context()

	long := strings.Repeat("x", 200_000)

	var got string
	if err := call(ctx, pipe, me, "echo", long, &got); err != nil || got != long {
		t.Errorf("echo returned %d characters, %v", len(got), err)
	}

	if err := call(ctx, pipe, me, "nonsense", nil, nil); err == nil || err.Error() != "unknown nonsense" {
		t.Errorf("error = %v, want the server's", err)
	}

	if err := call(ctx, pipe, me+1, "echo", "secret", nil); err == nil || !strings.Contains(err.Error(), "another program") {
		t.Errorf("a pipe of another process was trusted: %v", err)
	}

	// Another program must not be able to answer instead of the service.
	if l, err := winio.ListenPipe(pipe, nil); err == nil {
		l.Close()
		t.Error("the pipe could be created twice")
	}

	if err := Call(ctx, Status, nil, nil); !errors.Is(err, ErrNotRunning) {
		t.Errorf("without a service: %v, want ErrNotRunning", err)
	}

	// A client that never finishes, and a server that stops while working.
	idle, err := winio.DialPipe(pipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()

	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	if err := call(short, pipe, me, "wait", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting call: %v, want the deadline", err)
	}
}

// The pipe has no buffer, so a request is only sent once the server has read all
// of it. If the server left a byte unread, both sides would wait for each other.
func TestRequestsOfEveryLength(t *testing.T) {
	pipe := startServer(t)
	me := uint32(os.Getpid())

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		bad  []string
		slot = make(chan struct{}, 16)
	)

	for n := range 2100 {
		slot <- struct{}{}

		wg.Go(func() {
			defer func() { <-slot }()

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			want := strings.Repeat("x", n)

			var got string
			if err := call(ctx, pipe, me, "echo", want, &got); err != nil || got != want {
				raw, _ := json.Marshal(want)
				req, _ := json.Marshal(request{Method: "echo", Params: raw})

				mu.Lock()
				defer mu.Unlock()

				bad = append(bad, fmt.Sprintf("%d bytes: %v", len(req), err))
			}
		})
	}

	wg.Wait()

	if len(bad) > 0 {
		t.Errorf("%d requests failed:\n%s", len(bad), strings.Join(bad, "\n"))
	}
}

// Programs that an administrator runs without elevation have the Administrators
// group disabled in their token, as here.
func TestOnlyAdministratorsMayConnect(t *testing.T) {
	pipe := startServer(t)

	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}

	var self, limited windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY, &self); err != nil {
		t.Fatal(err)
	}
	defer self.Close()

	advapi := windows.NewLazySystemDLL("advapi32.dll")
	disable := windows.SIDAndAttributes{Sid: admins}

	const disableMaxPrivilege = 1

	r, _, err := advapi.NewProc("CreateRestrictedToken").Call(uintptr(self), disableMaxPrivilege, 1, uintptr(unsafe.Pointer(&disable)), 0, 0, 0, 0, uintptr(unsafe.Pointer(&limited)))
	if r == 0 {
		t.Fatal(err)
	}
	defer limited.Close()

	runtime.LockOSThread()

	if r, _, err := advapi.NewProc("ImpersonateLoggedOnUser").Call(uintptr(limited)); r == 0 {
		t.Fatal(err)
	}

	p, _ := windows.UTF16PtrFromString(pipe)
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)

	if err := windows.RevertToSelf(); err != nil {
		t.Fatal(err) // keeps the thread locked, so that Go discards it
	}

	runtime.UnlockOSThread()

	if err == nil {
		windows.CloseHandle(h)
	}

	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Errorf("connecting without administrator rights: %v, want access denied", err)
	}
}
