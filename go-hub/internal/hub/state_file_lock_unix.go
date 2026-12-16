//go:build !windows

package hub

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const envDirectoryLock = true

// The installer holds this directory across replacement and rollback. Locking
// the env inode instead would lose exclusion on the first atomic rename.
func withEnvWriter(path string, fn func() error) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if err == unix.EWOULDBLOCK {
			return errEnvWriterBusy
		}
		return err
	}
	return fn()
}

func withStateFileLock(path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN) // best effort on close path
	return fn()
}
