// Package mesh connects embedded MCP clients through an existing local MeshD.
package mesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	return stdio(ctx, socket, peer, service, input, output, nil)
}

func stdio(ctx context.Context, socket, peer, service string, input io.Reader, output io.Writer, private *privateRoute) error {
	if peer == "" || service == "" {
		return errors.New("expected mesh socket, peer and service")
	}
	client, err := meshcore.New(socket)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	return connectstdio.Pump(ctx, input, connectstdio.Options{
		MaxFrameBytes: connectstdio.MeshFrameBytes, NewOperationID: meshRequestID,
		Send: func(ctx context.Context, frame connectstdio.Frame) error {
			id := frame.OperationID
			if id == "" {
				key, err := meshRequestID()
				if err != nil {
					return err
				}
				id = key
			}
			req := meshcore.SendRequest{Peer: peer, Service: service, TaskID: id, Body: frame.Payload}
			var sealed []byte
			if private != nil {
				var err error
				sealed, err = private.seal(id, nil, frame.Payload)
				if err != nil {
					return err
				}
				req.Body = sealed
			}
			unknown := func(err error) error {
				if frame.OperationID == "" || err == nil {
					return err
				}
				return fmt.Errorf("task_outcome_unknown (operationID=%s): %w", id, err)
			}
			reply, err := client.Send(ctx, req)
			if err != nil {
				return unknown(err)
			}
			if private != nil {
				reply, _, err = private.open(id, sealed, reply)
				if err != nil {
					return unknown(err)
				}
			}
			if frame.OperationID != "" {
				var request, response map[string]json.RawMessage
				if json.Unmarshal(frame.Payload, &request) != nil || json.Unmarshal(reply, &response) != nil ||
					string(response["jsonrpc"]) != `"2.0"` || !sameRPCID(request["id"], response["id"]) ||
					(response["result"] == nil) == (response["error"] == nil) {
					return unknown(connectstdio.ErrInvalidFrame)
				}
			} else if bytes.Equal(bytes.TrimSpace(reply), []byte("null")) {
				return nil
			}
			return unknown(encoder.Encode(reply))
		},
	})
}

func sameRPCID(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if a[0] == '"' && b[0] == '"' {
		var x, y string
		return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && x == y
	}
	return bytes.Equal(a, b)
}
