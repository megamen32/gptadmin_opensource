//go:build !linux

package nodebudget

import "os/exec"

func Enable() error                   { return nil }
func Prepare(cmd *exec.Cmd) *exec.Cmd { return cmd }
func Start(cmd *exec.Cmd) error       { return cmd.Start() }
