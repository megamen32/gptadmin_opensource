package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// This ID is presentation-only. Never use it to authenticate a registration,
// route a command, or change the machine pin recorded on a task or workspace.
var localPhysicalMachineID = sync.OnceValue(func() string {
	if runtime.GOOS == "linux" {
		for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
			raw, err := os.ReadFile(path)
			if err == nil {
				if id := physicalIDFromObservation(runtime.GOOS, string(raw)); id != "" {
					return id
				}
			}
		}
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.CommandContext(ctx, "/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice")
	case "windows":
		root := os.Getenv("SystemRoot")
		if !filepath.IsAbs(root) {
			return ""
		}
		command = exec.CommandContext(ctx, filepath.Join(root, "System32", "reg.exe"), "query", `HKLM\SOFTWARE\Microsoft\Cryptography`, "/v", "MachineGuid", "/reg:64")
	default:
		return ""
	}
	raw, err := command.Output()
	if err != nil {
		return ""
	}
	return physicalIDFromObservation(runtime.GOOS, string(raw))
})

var (
	platformUUID       = regexp.MustCompile(`(?m)^\s*"IOPlatformUUID"\s*=\s*"([[:xdigit:]-]+)"\s*$`)
	windowsMachineGUID = regexp.MustCompile(`(?im)^\s*MachineGuid[ \t]+REG_SZ[ \t]+([[:xdigit:]-]+)[ \t\r]*$`)
)

func physicalIDFromObservation(platform, value string) string {
	switch platform {
	case "linux":
		value = strings.TrimSpace(value)
	case "darwin":
		match := platformUUID.FindStringSubmatch(value)
		if match == nil {
			return ""
		}
		value = match[1]
	case "windows":
		match := windowsMachineGUID.FindStringSubmatch(value)
		if match == nil {
			return ""
		}
		value = match[1]
	default:
		return ""
	}
	value = strings.ToLower(strings.ReplaceAll(value, "-", ""))
	if len(value) != 32 || value == strings.Repeat("0", 32) {
		return ""
	}
	if _, err := hex.DecodeString(value); err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte("gptadmin-ui-physical-machine-v1\x00" + platform + "\x00" + value))
	return "p" + hex.EncodeToString(sum[:])
}
