package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
	"io"
	"os/exec"
	"strings"
	"testing"
)

func TestStdioTransportError(t *testing.T) {
	protocolFailure := errors.New("unmatched response")
	for _, tc := range []struct {
		name                           string
		transportErr, contextErr, want error
	}{
		{"success", nil, nil, nil},
		{"completed before cancellation", nil, context.Canceled, nil},
		{"unrelated EOF", io.EOF, nil, io.EOF},
		{"canceled pipe", io.EOF, context.Canceled, context.Canceled},
		{"deadline closes pipe", io.ErrClosedPipe, context.DeadlineExceeded, context.DeadlineExceeded},
		{"protocol failure", protocolFailure, nil, protocolFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stdioTransportError(tc.transportErr, tc.contextErr); got != tc.want {
				t.Fatalf("error=%v want %v", got, tc.want)
			}
		})
	}
}

// This is a local lifecycle unit test: cleanup cancels the caller after I/O
// has already failed. That later cancellation must not replace the cause.
type cancelOnCloseWriter struct {
	io.Writer
	onClose func()
}

func (w cancelOnCloseWriter) Close() error {
	w.onClose()
	return nil
}

type failingStdioWriter struct{}

func (failingStdioWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestStdioCallKeepsIOFailureWhenCleanupCancelsContext(t *testing.T) {
	for _, writeFails := range []bool{false, true} {
		name := "decode"
		if writeFails {
			name = "encode"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			var output io.Writer = io.Discard
			if writeFails {
				output = failingStdioWriter{}
			}
			stdin := cancelOnCloseWriter{Writer: output, onClose: func() {
				cancel()
				close(done)
			}}
			session := &stdioClient{
				cmd: &exec.Cmd{}, stdin: stdin, enc: json.NewEncoder(stdin),
				dec:  json.NewDecoder(strings.NewReader("{invalid")),
				done: done,
			}
			c := New()
			c.stdio["cleanup-cancel"] = session
			_, err := c.Request(ctx, supervisor.Agent{
				Ref: "cleanup-cancel", Transport: "stdio", Enabled: true,
			}, "tools/list", nil)
			if ctx.Err() != context.Canceled {
				t.Fatal("cleanup did not cancel the context")
			}
			if writeFails {
				if !errors.Is(err, io.ErrClosedPipe) {
					t.Fatalf("error=%v want original closed pipe", err)
				}
			} else {
				var syntax *json.SyntaxError
				if !errors.As(err, &syntax) {
					t.Fatalf("error=%v want original JSON syntax error", err)
				}
			}
		})
	}
}
