// Package filelock provides advisory file locks that the operating system
// releases when the holding process ends.
package filelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// ErrHeld reports that another holder has the lock.
var ErrHeld = errors.New("filelock: lock is held")

const retryInterval = 50 * time.Millisecond

// Lock is one held lock.
type Lock struct{ file *os.File }

// Try takes the exclusive lock on path without waiting, creating the file when
// it is missing.
func Try(path string) (*Lock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err == nil {
		return &Lock{file: file}, nil
	}
	_ = file.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, ErrHeld
	}
	return nil, fmt.Errorf("lock %s: %w", path, err)
}

// Wait takes the exclusive lock on path, waiting until it is free or ctx ends.
// It reports whether it had to wait.
func Wait(ctx context.Context, path string) (lock *Lock, waited bool, err error) {
	for {
		lock, err = Try(path)
		if !errors.Is(err, ErrHeld) {
			return lock, waited, err
		}
		waited = true
		select {
		case <-ctx.Done():
			return nil, waited, ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}

// Release gives the lock back. The lock file stays in place.
func (l *Lock) Release() { _ = l.file.Close() }
