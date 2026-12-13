//go:build !android

package main

import (
	"github.com/godbus/dbus/v5"
	"os/exec"
)

func autostart(string, string, bool) error { return nil } // XDG autostart runs only in desktop sessions.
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
	if exec.Command("notify-send", "--app-name=GPTAdmin", "GPTAdmin status", s).Run() == nil {
		previous = s
	}
}
