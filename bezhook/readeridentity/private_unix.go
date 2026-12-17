//go:build !windows

package readeridentity

import (
	"errors"
	"os"
	"syscall"
)

func createPrivateDir(path string) error { return os.Mkdir(path, 0700) }

func checkPrivate(path string, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.IsDir() != directory || (!directory && !info.Mode().IsRegular()) || info.Mode().Perm()&0077 != 0 {
		return errors.New("identity storage is not private")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != uint32(os.Geteuid()) {
		return errors.New("identity storage has another owner")
	}
	return nil
}
