package agent

import (
	"runtime"

	"golang.org/x/sys/windows"
)

var procSetThreadExecutionState = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadExecutionState")

// keepAwake stops the computer from going to sleep by itself until the returned
// function is called. The screen may still turn off.
func keepAwake() (stop func()) {
	const (
		continuous     = 0x80000000 // ES_CONTINUOUS
		systemRequired = 0x00000001 // ES_SYSTEM_REQUIRED
	)

	done := make(chan struct{})

	go func() {
		// The setting belongs to a thread.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		procSetThreadExecutionState.Call(continuous | systemRequired) //nolint:errcheck
		<-done
		procSetThreadExecutionState.Call(continuous) //nolint:errcheck
	}()

	return func() { close(done) }
}
