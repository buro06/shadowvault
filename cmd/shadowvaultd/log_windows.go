package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows/svc/eventlog"
)

const maxLogSize = 5 << 20

// logFile is a log that keeps one older file next to it.
type logFile struct {
	path string
	max  int64

	mu   sync.Mutex
	f    *os.File
	size int64
}

func openLog(path string, max int64) (*logFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}

	l := &logFile{path: path, max: max}

	return l, l.open()
}

func (l *logFile) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}

	info, err := f.Stat()
	if err != nil {
		f.Close() //nolint:errcheck
		return err
	}

	l.f, l.size = f, info.Size()

	return nil
}

func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.f != nil && l.size > 0 && l.size+int64(len(p)) > l.max {
		l.f.Close()                      //nolint:errcheck
		os.Rename(l.path, l.path+".old") //nolint:errcheck // then the file just keeps growing
		l.f = nil
	}

	if l.f == nil {
		if err := l.open(); err != nil {
			return 0, err
		}
	}

	n, err := l.f.Write(p)
	l.size += int64(n)

	return n, err
}

func (l *logFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.f.Close()
}

// eventHandler also sends errors to the Windows event log.
type eventHandler struct {
	slog.Handler
	events *eventlog.Log
}

func (h eventHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		var b strings.Builder
		b.WriteString(r.Message)
		r.Attrs(func(a slog.Attr) bool {
			fmt.Fprintf(&b, "\n%s: %s", a.Key, a.Value)
			return true
		})

		h.events.Error(1, b.String()) //nolint:errcheck
	}

	return h.Handler.Handle(ctx, r)
}
