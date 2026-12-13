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

func fallback(previous, s string) bool {
	bus, err := dbus.SessionBus()
	if err != nil {
		return false
	}
	var watcher bool
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = bus.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.NameHasOwner", 0, "org.kde.StatusNotifierWatcher").Store(&watcher)
	return notifyChange(previous, s, err == nil && !watcher) && exec.CommandContext(ctx, "notify-send", "--app-name=GPTAdmin", "GPTAdmin status", s).Run() == nil
}
