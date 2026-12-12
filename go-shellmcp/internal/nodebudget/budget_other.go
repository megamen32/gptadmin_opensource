//go:build !linux

package nodebudget

import "os/exec"

func Enable() error             { return nil }
func Start(cmd *exec.Cmd) error { return cmd.Start() }
