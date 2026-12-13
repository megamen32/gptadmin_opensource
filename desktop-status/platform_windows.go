package main

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func fallback(string, string) bool         { return false }
func autostart(string, string, bool) error { return nil } // NSIS owns the Startup shortcut.
func executorRunning() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	want := filepath.Join(filepath.Dir(exe), "..", "bin", "shellmcp.exe")
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(snap)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		if !strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), "shellmcp.exe") {
			continue
		}
		proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, entry.ProcessID)
		if err != nil {
			continue
		}
		path := make([]uint16, 32768)
		n := uint32(len(path))
		err = windows.QueryFullProcessImageName(proc, 0, &path[0], &n)
		windows.CloseHandle(proc)
		if err == nil && strings.EqualFold(windows.UTF16ToString(path[:n]), want) {
			return true
		}
	}
	return false
}
