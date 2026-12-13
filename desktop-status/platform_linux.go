//go:build !android

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

func autostart(_ string, exe string, on bool) error {
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	file := filepath.Join(dir, "autostart", "gptadmin-status.desktop")
	if !on {
		err = os.Remove(file)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if strings.ContainsAny(exe, "\n\r") {
		return errors.New("invalid desktop executable path")
	}
	if err = os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	quoted := strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, "`", "\\\\`", `$`, `\\$`, `%`, `%%`).Replace(exe)
	return os.WriteFile(file, []byte("[Desktop Entry]\nType=Application\nName=GPTAdmin Status\nExec=\""+quoted+"\" run\nTerminal=false\n"), 0600)
}

var previous string

func fallback(s string) {
	bus, err := dbus.SessionBus()
	if err != nil {
		return
	}
	var watcher bool
	if bus.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, "org.kde.StatusNotifierWatcher").Store(&watcher) != nil || watcher || previous == s {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if exec.CommandContext(ctx, "notify-send", "--app-name=GPTAdmin", "GPTAdmin status", s).Run() == nil {
		previous = s
	}
}
