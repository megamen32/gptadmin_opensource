//go:build linux || darwin

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func executorRunning() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	dir := filepath.Join(filepath.Dir(exe), "..", "bin")
	if prefix := os.Getenv("PREFIX"); prefix != "" && strings.HasPrefix(prefix, "/data/data/com.termux/") {
		dir = filepath.Join(prefix, "bin")
	}
	if _, err := os.Stat("/proc/self/exe"); err == nil {
		links, _ := filepath.Glob("/proc/[0-9]*/exe")
		for _, link := range links {
			target, err := os.Readlink(link)
			if err == nil && (target == filepath.Join(dir, "shellmcp") || target == filepath.Join(dir, "gptadmin-shellmcp")) {
				return true
			}
		}
		return false
	}
	data, err := exec.Command("/bin/ps", "-axo", "comm=").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == filepath.Join(dir, "shellmcp") {
			return true
		}
	}
	return false
}
