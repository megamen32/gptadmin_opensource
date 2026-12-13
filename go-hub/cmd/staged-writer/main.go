//go:build stagedcommit

package main

import (
	"fmt"
	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	"os"
	"syscall"
)

var slot = "controller"

func main() {
	// Only the isolated fixture can arm these one-shot process barriers.
	if len(os.Args) == 5 && os.Args[1] == "commit" {
		path := os.Args[2]
		if os.Remove(path+".pause") == nil {
			if err := os.WriteFile(path+".paused", []byte(fmt.Sprint(os.Getpid())), 0600); err != nil {
				panic(err)
			}
			syscall.Kill(os.Getpid(), syscall.SIGSTOP)
		}
	}
	if err := quorum.RunStagedWriter(os.Args[1:], os.Stdin, slot); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if len(os.Args) == 5 && os.Remove(os.Args[2]+".lose-ack") == nil {
		syscall.Kill(os.Getpid(), syscall.SIGKILL)
	}
}
