package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"time"
)

const standbyActivation = "ACTIVATE\n"

// awaitStandbyActivation only opens the local startup gate. The Node runtime
// must still acquire the existing state lock and satisfy normal admission.
func awaitStandbyActivation(ctx context.Context, input *os.File, output io.Writer, address string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := json.NewEncoder(output).Encode(map[string]any{
		"state": "prepared", "pid": os.Getpid(), "addr": address,
	}); err != nil {
		return err
	}
	received := make(chan bool, 1)
	go func() {
		var command [len(standbyActivation)]byte
		_, err := io.ReadFull(input, command[:])
		received <- err == nil && string(command[:]) == standbyActivation
	}()
	select {
	case accepted := <-received:
		if !accepted {
			return errors.New("standby activation controller closed or refused")
		}
		return ctx.Err()
	case <-ctx.Done():
		_ = input.Close()
		return ctx.Err()
	}
}

func standbyListenerAllowed(listener net.Listener) bool {
	addr, ok := listener.Addr().(*net.TCPAddr)
	return ok && addr.IP.IsLoopback()
}
