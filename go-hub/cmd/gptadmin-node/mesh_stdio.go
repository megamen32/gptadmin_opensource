package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

func meshRequestID() (string, error) {
	var key [32]byte
	_, err := rand.Read(key[:])
	return hex.EncodeToString(key[:]), err
}

func meshStdio(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	if len(args) != 3 || args[1] == "" || args[2] == "" {
		return errors.New("expected mesh socket, peer and service")
	}
	client, err := meshcore.New(args[0])
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	return shell.PumpStdio(ctx, input, shell.StdioOptions{
		MaxFrameBytes: 128 * 1024, NewOperationID: meshRequestID,
		Send: func(ctx context.Context, frame shell.StdioFrame) error {
			id := frame.OperationID
			if id == "" {
				key, err := meshRequestID()
				if err != nil {
					return err
				}
				id = key
			}
			reply, err := client.Send(ctx, meshcore.SendRequest{Peer: args[1], Service: args[2], TaskID: id, Body: frame.Payload})
			if err != nil {
				return err
			}
			if bytes.Equal(reply, []byte("null")) {
				return nil
			}
			return encoder.Encode(reply)
		},
	})
}
