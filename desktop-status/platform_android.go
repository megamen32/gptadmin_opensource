package main

import (
	"context"
	"os/exec"
	"time"
)

// This ID belongs only to our Termux:API notification, never the Termux foreground service.
const notificationID = "478216"

func termux(command string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, command, args...).Run()
}
func autostart(_ string, _ string, on bool) error {
	if !on {
		return termux("termux-notification-remove", notificationID)
	}
	_, err := exec.LookPath("termux-notification")
	return err
}
func display(status func() string, active func() bool, _ func() error) error {
	defer termux("termux-notification-remove", notificationID)
	previous := ""
	for elapsed := time.Duration(0); active(); elapsed += time.Second {
		if refreshDue(elapsed, 30*time.Second, false) {
			text := status()
			if notifyChange(previous, text, active()) {
				if err := termux("termux-notification", "--id", notificationID, "--title", "BezHands", "--content", text, "--alert-once", "--priority", "low"); err != nil {
					return err
				}
				previous = text
			}
		}
		time.Sleep(time.Second)
	}
	return nil
}
