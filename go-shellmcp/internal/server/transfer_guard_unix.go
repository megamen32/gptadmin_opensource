//go:build linux || darwin

package server

import (
	"errors"
	"os"
	"syscall"
)

// The directory inode survives rename. All cooperating uploaders lock it only after staging.
func lockTransferParent(parent *os.Root) (*os.File, error) {
	dir, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("destination directory busy")
		}
		return nil, err
	}
	return dir, nil
}
