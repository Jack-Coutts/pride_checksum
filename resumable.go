package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

type readSeekStatCloser interface {
	io.Reader
	io.Seeker
	io.Closer
	Stat() (os.FileInfo, error)
}

// A dropped network share can take tens of seconds to reconnect.
var readRetryBackoff = []time.Duration{
	2 * time.Second,
	10 * time.Second,
	30 * time.Second,
}

var fileOpBackoff = []time.Duration{
	50 * time.Millisecond,
	150 * time.Millisecond,
	300 * time.Millisecond,
}

func retryFileOp(op func() error) error {
	err := op()
	for _, delay := range fileOpBackoff {
		if err == nil {
			return nil
		}
		time.Sleep(delay)
		err = op()
	}
	return err
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type resumableFile struct {
	ctx        context.Context
	path       string
	openFn     func() (readSeekStatCloser, error)
	onRetry    func(attempt, maxAttempts int)
	file       readSeekStatCloser
	origSize   int64
	origMod    time.Time
	offset     int64
	retries    int
	pendingErr error
}

func openResumableFile(ctx context.Context, path string, onRetry func(attempt, maxAttempts int)) (*resumableFile, error) {
	return openResumableFileWith(ctx, path, func() (readSeekStatCloser, error) {
		return os.Open(path)
	}, onRetry)
}

func openResumableFileWith(
	ctx context.Context,
	path string,
	openFn func() (readSeekStatCloser, error),
	onRetry func(attempt, maxAttempts int),
) (*resumableFile, error) {
	file, err := openFn()
	if err != nil {
		return nil, withHints(
			fmt.Errorf("could not open %q: %w", path, err),
			"Check that the file is not open in another program.",
			"If this is a mapped network drive, check that the connection is still active.",
		)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, withHints(
			fmt.Errorf("could not inspect %q: %w", path, err),
			"Check that the file still exists and is not locked by another program.",
		)
	}
	return &resumableFile{
		ctx:      ctx,
		path:     path,
		openFn:   openFn,
		onRetry:  onRetry,
		file:     file,
		origSize: info.Size(),
		origMod:  info.ModTime(),
	}, nil
}

func (r *resumableFile) Size() int64 {
	return r.origSize
}

func (r *resumableFile) Close() error {
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file = nil
	return err
}

func (r *resumableFile) Read(p []byte) (int, error) {
	for {
		if r.ctx.Err() != nil {
			return 0, r.ctx.Err()
		}
		if r.pendingErr != nil {
			err := r.pendingErr
			r.pendingErr = nil
			if reopenErr := r.reopenAfterError(err); reopenErr != nil {
				return 0, reopenErr
			}
		}

		n, err := r.file.Read(p)
		if n > 0 {
			r.offset += int64(n)
			// Progress since the last failure earns a fresh set of retries, so a long run survives several separate drops.
			r.retries = 0
			if err != nil && !errors.Is(err, io.EOF) {
				// Return the valid bytes first, then reopen before the next read.
				_ = r.Close()
				r.pendingErr = err
				return n, nil
			}
			return n, err
		}
		if err == nil || errors.Is(err, io.EOF) {
			return 0, err
		}
		if r.ctx.Err() != nil {
			return 0, r.ctx.Err()
		}

		_ = r.Close()
		if reopenErr := r.reopenAfterError(err); reopenErr != nil {
			return 0, reopenErr
		}
	}
}

func (r *resumableFile) reopenAfterError(lastErr error) error {
	maxRetries := len(readRetryBackoff)
	for r.retries < maxRetries {
		delay := readRetryBackoff[r.retries]
		r.retries++
		if r.onRetry != nil {
			r.onRetry(r.retries, maxRetries)
		}

		if err := sleepContext(r.ctx, delay); err != nil {
			return err
		}

		file, err := r.openFn()
		if err != nil {
			lastErr = err
			continue
		}
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			lastErr = err
			continue
		}
		// Never resume over a modified file because that would produce a wrong checksum.
		if info.Size() != r.origSize || !info.ModTime().Equal(r.origMod) {
			_ = file.Close()
			return withHints(
				fmt.Errorf("could not resume reading %q after %d bytes: file changed during read", r.path, r.offset),
				"Wait until any program writing to this file has finished, then run the checksum again.",
			)
		}
		pos, err := file.Seek(r.offset, io.SeekStart)
		if err != nil {
			_ = file.Close()
			lastErr = err
			continue
		}
		if pos != r.offset {
			_ = file.Close()
			return fmt.Errorf("could not resume reading %q at byte %d: seek landed at %d", r.path, r.offset, pos)
		}

		r.file = file
		return nil
	}

	return withHints(
		fmt.Errorf("could not read %q after %d bytes: %w", r.path, r.offset, lastErr),
		"Check that the file is not open in another program and was fully copied before running the checksum.",
		"If this is a mapped network drive, try running again or copying the file to a local drive first.",
	)
}
