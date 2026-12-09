package system

import "golang.org/x/sys/unix"

func memTotalMB() int64 {
	bytes, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return int64(bytes / (1024 * 1024))
}
