// Package ipc is how programs control the service: over a named pipe that only
// administrators can open. Each connection carries one JSON request and one
// JSON reply.
package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"shadowvault/internal/config"
)

// Methods of the service. Package control defines their parameters.
const (
	Status      = "status"       // -> control.Status
	SaveJob     = "save-job"     // config.Job -> config.Job
	DeleteJob   = "delete-job"   // job ID
	RunJob      = "run-job"      // job ID
	Cancel      = "cancel"       //
	SetPassword = "set-password" // the repository password

	CreateKey     = "create-key"     // -> control.Key
	ScanHost      = "scan-host"      // control.Host -> []repo.HostKey
	Setup         = "setup"          // control.SetupRequest
	Disconnect    = "disconnect"     //
	Snapshots     = "snapshots"      // -> []repo.Snapshot
	Browse        = "browse"         // control.Location -> []repo.Item
	Restore       = "restore"        // control.RestoreRequest
	CancelRestore = "cancel-restore" //
	Retention     = "retention"      // -> repo.Retention
	SetRetention  = "set-retention"  // repo.Retention
	Usage         = "usage"          // -> repo.Usage
	RecoveryFile  = "recovery-file"  // the repository password -> []byte
)

const (
	maxMessage     = 4 << 20
	requestTimeout = 10 * time.Second
	// Only the system and administrators, and not over the network.
	access = "D:P(A;;GA;;;SY)(A;;GA;;;BA)"
)

// ErrNotRunning means there is no service to talk to.
var ErrNotRunning = errors.New("the ShadowVault service is not running")

var errMissing = fmt.Errorf("%w: it is not installed; run \"shadowvaultd install\"", ErrNotRunning)

type request struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type reply struct {
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// Handler answers a request. The result is sent as JSON.
type Handler func(ctx context.Context, method string, params json.RawMessage) (any, error)

func pipeName(service string) string { return `\\.\pipe\` + service }

// Listen creates the service's pipe. It fails if another program already has it.
func Listen() (net.Listener, error) {
	l, err := winio.ListenPipe(pipeName(config.ServiceName()), &winio.PipeConfig{SecurityDescriptor: access})
	if err != nil {
		return nil, fmt.Errorf("create control pipe: %w", err)
	}

	return l, nil
}

// Serve answers requests until ctx ends.
func Serve(ctx context.Context, l net.Listener, handle Handler) {
	defer context.AfterFunc(ctx, func() { l.Close() })() //nolint:errcheck

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		conn, err := l.Accept()
		if ctx.Err() != nil || errors.Is(err, winio.ErrPipeListenerClosed) {
			return
		}

		if err != nil { // that client gave up
			time.Sleep(100 * time.Millisecond)
			continue
		}

		wg.Go(func() {
			defer conn.Close()                                      //nolint:errcheck
			defer context.AfterFunc(ctx, func() { conn.Close() })() //nolint:errcheck

			answer(ctx, conn, handle)
		})
	}
}

func answer(ctx context.Context, conn net.Conn, handle Handler) {
	conn.SetReadDeadline(time.Now().Add(requestTimeout)) //nolint:errcheck

	var (
		req request
		rep reply
	)

	if err := json.NewDecoder(io.LimitReader(conn, maxMessage)).Decode(&req); err != nil {
		return
	}

	result, err := handle(ctx, req.Method, req.Params)
	if err == nil {
		rep.Result, err = json.Marshal(result)
	}

	if err != nil {
		rep = reply{Error: err.Error()}
	}

	conn.SetWriteDeadline(time.Now().Add(requestTimeout)) //nolint:errcheck
	json.NewEncoder(conn).Encode(rep)                     //nolint:errcheck // the client is gone
}

// Call asks the service to do something. result may be nil.
func Call(ctx context.Context, method string, params, result any) error {
	service := config.ServiceName()

	pid, err := servicePID(service)
	if err != nil {
		return err
	}

	return call(ctx, pipeName(service), pid, method, params, result)
}

// call sends a request to a pipe that must belong to process pid. Without that
// check, any program could create the pipe while the service is stopped and be
// handed the repository password.
func call(ctx context.Context, pipe string, pid uint32, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}

	// Nothing may follow the JSON value, not even the line break that
	// json.Encoder adds: the server stops reading where the value ends, and
	// Write returns only when everything has been read.
	data, err := json.Marshal(request{Method: method, Params: raw})
	if err != nil {
		return err
	}

	conn, err := winio.DialPipeContext(ctx, pipe)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return errors.New("only administrators can control the service; run as administrator")
	}

	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotRunning, err)
	}
	defer conn.Close()                                      //nolint:errcheck
	defer context.AfterFunc(ctx, func() { conn.Close() })() //nolint:errcheck

	if err := checkServer(conn, pid); err != nil {
		return err
	}

	if _, err := conn.Write(data); err != nil {
		return fmt.Errorf("send the request to the service: %w", err)
	}

	var rep reply
	if err := json.NewDecoder(conn).Decode(&rep); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return fmt.Errorf("the service did not answer: %w", err)
	}

	if rep.Error != "" {
		return errors.New(rep.Error)
	}

	if result == nil {
		return nil
	}

	return json.Unmarshal(rep.Result, result)
}

var procServerPID = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetNamedPipeServerProcessId")

func checkServer(conn net.Conn, pid uint32) error {
	f, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return errors.New("cannot tell which program owns the control pipe")
	}

	var got uint32
	if r, _, err := procServerPID.Call(f.Fd(), uintptr(unsafe.Pointer(&got))); r == 0 {
		return fmt.Errorf("find the owner of the control pipe: %w", err)
	}

	if got != pid {
		return fmt.Errorf("the control pipe belongs to another program (process %d), not to the service", got)
	}

	return nil
}

// State of the service.
const (
	Missing = "missing"
	Stopped = "stopped" // or starting or stopping
	Running = "running"
)

// ServiceState reports whether the service is installed and running.
func ServiceState() (string, error) {
	_, err := servicePID(config.ServiceName())

	switch {
	case err == nil:
		return Running, nil
	case errors.Is(err, errMissing):
		return Missing, nil
	case errors.Is(err, ErrNotRunning):
		return Stopped, nil
	default:
		return "", err
	}
}

func servicePID(name string) (uint32, error) {
	m, err := mgr.Connect()
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return 0, errors.New("only administrators can control the service; run as administrator")
	}

	if err != nil {
		return 0, err
	}
	defer m.Disconnect() //nolint:errcheck

	s, err := m.OpenService(name)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return 0, errMissing
	}

	if err != nil {
		return 0, err
	}
	defer s.Close() //nolint:errcheck

	st, err := s.Query()
	if err != nil {
		return 0, err
	}

	if st.State != svc.Running {
		return 0, fmt.Errorf("%w; run \"shadowvaultd start\"", ErrNotRunning)
	}

	return st.ProcessId, nil
}
