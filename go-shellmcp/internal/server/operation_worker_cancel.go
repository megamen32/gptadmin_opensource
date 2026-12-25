//go:build linux || darwin

package server

import (
	"context"
	"crypto/cipher"
	"errors"
	"os"
	"time"
)

// Called only after the control path authenticates a cancel for the original
// job. A cancellation is per accepted operation, not a process ID or signal.
func (s *Server) stageDetachedWorkerCancel(root *os.Root, planned workerRunIdentity) error {
	a, err := s.handoffCipher()
	if err != nil {
		return err
	}
	intent, err := readWorkerFrame(root, "intent.sealed")
	if err != nil {
		return err
	}
	proof, err := openWorkerFrame(a, workerIntentFrame, planned, intent)
	if err != nil {
		return err
	}
	clear(proof)
	frame, err := sealWorkerFrame(a, workerCancelFrame, planned, []byte("cancel"))
	if err != nil {
		return err
	}
	if err = commitWorkerFrame(root, "cancel.sealed", frame); os.IsExist(err) {
		return verifyDetachedWorkerCancel(root, a, planned)
	}
	return err
}

func verifyDetachedWorkerCancel(root *os.Root, a cipher.AEAD, planned workerRunIdentity) error {
	frame, err := readWorkerFrame(root, "cancel.sealed")
	if err != nil {
		return err
	}
	plain, err := openWorkerFrame(a, workerCancelFrame, planned, frame)
	if err != nil {
		return err
	}
	defer clear(plain)
	if string(plain) != "cancel" {
		return errors.New("invalid worker cancellation frame")
	}
	return nil
}

func detachedWorkerCancellation(parent context.Context, root *os.Root, a cipher.AEAD, actual workerRunIdentity) (context.Context, func()) {
	planned := actual
	planned.Invocation = ""
	ctx, cancel := context.WithCancel(parent)
	// If the control state cannot be read safely, do not start an effect. If a
	// read fails while one is already running, cancel through the ordinary
	// command context and preserve that command's terminal evidence.
	check := func() {
		if err := verifyDetachedWorkerCancel(root, a, planned); !os.IsNotExist(err) {
			cancel()
		}
	}
	check()
	if ctx.Err() != nil {
		return ctx, cancel
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				check()
			}
		}
	}()
	return ctx, func() { cancel(); <-finished }
}
