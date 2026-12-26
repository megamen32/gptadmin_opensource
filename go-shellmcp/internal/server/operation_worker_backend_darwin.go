package server

import (
	"context"
	"errors"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"golang.org/x/sys/unix"
)

// launchd stops a job by its process group. A worker in a session of its own is
// outside that group and is adopted by launchd when the executor exits.
func detachedWorkerBackend() string { return "process" }

func currentWorkerBoot() (string, error) {
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil || len(boot) != 36 {
		return "", errors.New("worker boot identity unavailable")
	}
	return boot, nil
}

func detachedWorkerInvocation(context.Context, string) (string, error) {
	return workerRandomInvocation()
}

func (s *Server) launchDetachedWorker(_ context.Context, _ workerRunIdentity, _ shell.Request, args []string) error {
	return startWorkerSession(s.detachedWorkerExecutable, args)
}

// A session child inherits every limit of the daemon, so there is nothing to compare.
func workerConfinement() map[string]string { return nil }
func currentUmask() (int, bool)            { return 0, false }
func applyUmask(int)                       {}

// The only backend here starts the worker as a child, which inherits them.
func commandResourceLimits() map[string][2]uint64           { return nil }
func applyResourceLimits(wanted map[string][2]uint64) error { return nil }
