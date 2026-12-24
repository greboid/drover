package internal

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// WriteAtomic replaces path with raw through a synced temporary file.
func WriteAtomic(path string, raw []byte, perm fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Sync()
	}
	if ce := f.Close(); err == nil {
		err = ce
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// OpenLock opens, creating if needed, the lock file name in dir.
func OpenLock(dir, name string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0600)
}

// TryLock takes an exclusive flock on f, failing with EWOULDBLOCK if it is held.
func TryLock(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }

// LockFile flocks name in dir, failing with EWOULDBLOCK if it is held.
func LockFile(dir, name string) (*os.File, error) {
	f, err := OpenLock(dir, name)
	if err != nil {
		return nil, err
	}
	if err = TryLock(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// WaitLock opens path, creating it unless it is a directory, and waits until
// ctx ends for an exclusive flock on it. Closing the file releases the lock.
func WaitLock(ctx context.Context, path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0600)
	if errors.Is(err, syscall.EISDIR) {
		f, err = os.Open(path)
	}
	if err != nil {
		return nil, err
	}
	if err = WaitFlock(ctx, f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// WaitFlock waits until ctx ends for an exclusive flock on f.
func WaitFlock(ctx context.Context, f *os.File) error {
	for {
		err := TryLock(f)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
