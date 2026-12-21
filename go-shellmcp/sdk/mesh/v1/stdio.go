// Package mesh connects embedded MCP clients through an existing local MeshD.
package mesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/connectstdio"
	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

func meshRequestID() (string, error) {
	var key [32]byte
	_, err := rand.Read(key[:])
	return hex.EncodeToString(key[:]), err
}

// Stdio forwards MCP frames to the service selected during pairing.
func (c Connection) Stdio(ctx context.Context, input io.Reader, output io.Writer) error {
	return Stdio(ctx, c.socket, c.inv.Host, c.service, input, output)
}

// Stdio opens an already configured peer and service.
func Stdio(ctx context.Context, socket, peer, service string, input io.Reader, output io.Writer) error {
	if peer == "" || service == "" {
		return errors.New("expected mesh socket, peer and service")
	}
	client, err := meshcore.New(socket)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	return connectstdio.Pump(ctx, input, connectstdio.Options{
		MaxFrameBytes: 128 * 1024, NewOperationID: meshRequestID,
		Send: func(ctx context.Context, frame connectstdio.Frame) error {
			id := frame.OperationID
			if id == "" {
				key, err := meshRequestID()
				if err != nil {
					return err
				}
				id = key
			}
			reply, err := client.Send(ctx, meshcore.SendRequest{Peer: peer, Service: service, TaskID: id, Body: frame.Payload})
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
