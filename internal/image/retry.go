package image

import (
	"context"
	"errors"
	"io"
	"time"
)

// Kopia connects again by itself for a while. These make a restore, which may
// have gone on for hours, also survive a longer break.
const maxTries = 20

var retryDelay = 15 * time.Second // shorter in tests

// retrying continues reading a segment where it stopped after an error.
func retrying(open Opener) Opener {
	return func(ctx context.Context, partition, segment int) (io.ReadCloser, error) {
		r := &retryReader{open: func() (io.ReadCloser, error) { return open(ctx, partition, segment) }, ctx: ctx}
		return r, nil
	}
}

type retryReader struct {
	ctx   context.Context
	open  func() (io.ReadCloser, error)
	in    io.ReadCloser // nil if it must be opened
	at    int64
	tries int // since anything was read
}

func (r *retryReader) Read(b []byte) (int, error) {
	for {
		n, err := r.read(b)
		if n > 0 {
			r.at += int64(n)
			r.tries = 0

			return n, nil // an error comes again with the next call
		}

		if err == nil || errors.Is(err, io.EOF) {
			return 0, err
		}

		r.Close() //nolint:errcheck

		if r.tries++; r.tries >= maxTries {
			return 0, err
		}

		select {
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		case <-time.After(retryDelay):
		}
	}
}

func (r *retryReader) read(b []byte) (int, error) {
	if r.in == nil {
		in, err := r.open()
		if err != nil {
			return 0, err
		}

		r.in = in

		if _, err := io.CopyN(io.Discard, in, r.at); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}

			return 0, err
		}
	}

	return r.in.Read(b)
}

func (r *retryReader) Close() error {
	if r.in == nil {
		return nil
	}

	err := r.in.Close()
	r.in = nil

	return err
}
