package credential

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const (
	lockWait  = 30 * time.Second
	lockRetry = 50 * time.Millisecond
	// A holder keeps the time of its lock current, so an old lock was left behind.
	lockTouch = 2 * time.Second
	lockStale = time.Minute
)

var errLocked = errors.New("Claude Code is changing its sign-in right now; try again in a minute")

// Lock keeps Claude Code from renewing or storing the default sign-in until
// release is called. A session that waited reads the sign-in again before it
// renews it. The locks are directories, taken in the order Claude Code uses:
// one for renewals, the one older versions use for the same, and one for writes.
func (Store) Lock(ctx context.Context) (release func(), err error) {
	path, err := file("")
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	var held []string
	free := func() {
		for i := len(held) - 1; i >= 0; i-- {
			_ = os.Remove(held[i])
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, lockWait)
	defer cancel()
	for _, lock := range []string{filepath.Join(dir, ".oauth_refresh.lock"), dir + ".lock", filepath.Join(dir, ".storage-write.lock")} {
		if err := takeLock(waitCtx, lock); err != nil {
			free()
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				err = errLocked
			}
			return nil, err
		}
		held = append(held, lock)
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(lockTouch)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-ticker.C:
				for _, lock := range held {
					_ = os.Chtimes(lock, now, now)
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-stopped
		free()
	}, nil
}

func takeLock(ctx context.Context, path string) error {
	for {
		err := os.Mkdir(path, 0o700)
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) > lockStale && os.Remove(path) == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(lockRetry):
		}
	}
}
