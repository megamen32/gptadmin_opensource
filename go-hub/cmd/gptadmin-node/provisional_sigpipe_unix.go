//go:build unix

package main

import (
	"os/signal"
	"syscall"
)

func ignoreProvisionalSIGPIPE() { signal.Ignore(syscall.SIGPIPE) }
