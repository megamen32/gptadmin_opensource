package hub

import (
	"os"
	"path/filepath"
	"syscall"
)

func sameSequenceMetadata(before, after os.FileInfo) bool {
	a, aOK := before.Sys().(*syscall.Stat_t)
	b, bOK := after.Sys().(*syscall.Stat_t)
	return aOK && bOK && a.Ctim == b.Ctim && a.Size == b.Size && a.Mode == b.Mode && a.Uid == b.Uid
}

func trustedSequencePath(path string) bool {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || info.Mode().Perm()&0022 != 0 || (current == path && !info.Mode().IsRegular()) || (current != path && !info.IsDir()) {
			return false
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok || owner.Uid != 0 {
			return false
		}
		if current == "/" {
			return true
		}
	}
}

func sequenceQueueIdentity(path string, device, inode uint64) bool {
	var st syscall.Stat_t
	return inode != 0 && syscall.Lstat(path, &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFREG && uint64(st.Dev) == device && uint64(st.Ino) == inode
}
