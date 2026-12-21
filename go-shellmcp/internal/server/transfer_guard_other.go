//go:build !linux && !darwin

package server

import "os"

// These platforms retain process-local serialization and the final digest check.
func lockTransferParent(parent *os.Root) (*os.File, error) { return parent.Open(".") }
