package system

import (
	"os"
	"runtime"
)

type Info struct {
	Host  string `json:"host"`
	Arch  string `json:"arch"`
	Cores int    `json:"cores"`
	MemMB int64  `json:"mem_mb"`
	OS    string `json:"os"`
}

func Get() Info {
	host, _ := os.Hostname()
	return Info{Host: host, Arch: runtime.GOARCH, Cores: runtime.NumCPU(), MemMB: memTotalMB(), OS: runtime.GOOS + " " + runtime.GOARCH}
}
