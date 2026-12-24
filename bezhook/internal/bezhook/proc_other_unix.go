//go:build !windows && !linux

package bezhook

import "syscall"

// endWithParent has no kernel support here.
func endWithParent(*syscall.SysProcAttr) {}
