package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/megamen32/gptadmin/bezhook/readeridentity"
)

func provisionalPipes(input, output *os.File) bool {
	in, err := input.Stat()
	if err != nil || in.Mode()&os.ModeNamedPipe == 0 {
		return false
	}
	out, err := output.Stat()
	return err == nil && out.Mode()&os.ModeNamedPipe != 0
}

func verifyProvisionalIssuer(ctx context.Context) error {
	id, err := readeridentity.Prepare(os.Getenv("BEZHANDS_MANAGED_READER_IDENTITY_DIR"), false)
	if err != nil {
		return err
	}
	return readeridentity.VerifyIssuer(ctx, id.Label)
}

// awaitProvisional accepts confirmation only while its private parent pipes remain open.
func awaitProvisional(parent context.Context, input io.Reader, output io.Writer, timeout time.Duration, verify func(context.Context) error, commit func() (func(), error)) bool {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	command := make(chan bool, 1)
	closed := make(chan struct{}, 1)
	go func() {
		var value [8]byte
		_, err := io.ReadFull(input, value[:])
		if err != nil || string(value[:]) != "CONFIRM\n" {
			command <- false
			return
		}
		command <- true
		var extra [1]byte
		_, _ = input.Read(extra[:])
		closed <- struct{}{}
	}()
	select {
	case ok := <-command:
		if !ok {
			return false
		}
	case <-ctx.Done():
		return false
	}
	verified := make(chan bool, 1)
	go func() { verified <- verify(ctx) == nil }()
	select {
	case ok := <-verified:
		if !ok {
			return false
		}
	case <-closed:
		return false
	case <-ctx.Done():
		return false
	}
	select {
	case <-closed:
		return false
	default:
	}
	rollback := func() {}
	if commit != nil {
		var err error
		rollback, err = commit()
		if err != nil {
			return false
		}
	}
	if _, err := fmt.Fprintln(output, "READER_CONFIRMED"); err != nil {
		rollback()
		return false
	}
	if f, ok := input.(*os.File); ok {
		_ = f.Close()
	}
	if f, ok := output.(*os.File); ok {
		_ = f.Close()
	}
	return true
}

func commitProvisionalMarker(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return func() { _ = os.Remove(path) }, nil
}
