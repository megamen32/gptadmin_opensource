//go:build linux || darwin

package server

import (
	"os"
	"os/exec"
	"syscall"
)

// startWorkerSession starts the worker as the leader of a new session, away
// from the daemon's process group and terminal. It inherits no descriptors.
func startWorkerSession(executable string, args []string) error {
	cmd := exec.Command(executable, args...)
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap it while this daemon lives; afterwards init does.
	go func() { _ = cmd.Wait() }()
	return nil
}
