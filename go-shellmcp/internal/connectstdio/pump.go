// Package connectstdio adapts ordinary downstream MCP stdio frames to an
// already-authorized local transport. It does not choose routes or grant access.
package connectstdio

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

var ErrInvalidFrame = errors.New("invalid MCP stdio frame")

const MeshFrameBytes = 128 * 1024

// Validate applies the same framing rules to an individual MeshD delivery.
func Validate(payload []byte) error {
	if len(payload) > MeshFrameBytes {
		return ErrInvalidFrame
	}
	_, err := needsOperationID(payload)
	return err
}

// Frame contains the original JSON and optional transport-only operation ID.
// The authorized transport must retain the ID through receipt recovery. It must
// never serialize the ID into the client's JSON-RPC payload.
type Frame struct {
	Payload     json.RawMessage
	OperationID string
}

// Options provide explicit resource bounds and the caller-owned transport.
// Callers inject their standard operation ID generator. Send must not start
// another operation to recover an unknown result.
type Options struct {
	MaxFrameBytes  int
	NewOperationID func() (string, error)
	Send           func(context.Context, Frame) error
}

// Pump reads newline-delimited frames, preserving even node-response IDs.
// The transport owns its independent output/receipt stream and any reconnect.
// An error stops the input pump; no frame is replayed here.
func Pump(ctx context.Context, input io.Reader, options Options) error {
	if input == nil || options.MaxFrameBytes < 1 || options.MaxFrameBytes > int(^uint(0)>>1)-2 || options.NewOperationID == nil || options.Send == nil {
		return errors.New("stdio ingress requires an input, explicit frame limit, ID source and local transport")
	}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(nil, options.MaxFrameBytes+2)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Bytes()
		if len(line) > options.MaxFrameBytes {
			return fmt.Errorf("%w: frame exceeds limit", ErrInvalidFrame)
		}
		needsID, err := needsOperationID(line)
		if err != nil {
			return err
		}
		f := Frame{Payload: bytes.Clone(line)}
		if needsID {
			f.OperationID, err = ExplicitOperationID(line)
			if err == nil && f.OperationID == "" {
				f.OperationID, err = options.NewOperationID()
			}
			if err != nil {
				return err
			}
			if f.OperationID == "" {
				return errors.New("empty operation ID")
			}
		}
		if err := options.Send(ctx, f); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// ExplicitOperationID maps the existing MCP transport metadata to a MeshD
// task ID. Neither the JSON-RPC correlation ID nor tool arguments are keys.
func ExplicitOperationID(raw []byte) (string, error) {
	var fields map[string]json.RawMessage
	var params, meta map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return "", ErrInvalidFrame
	}
	if value, ok := fields["params"]; ok && json.Unmarshal(value, &params) != nil {
		return "", ErrInvalidFrame
	}
	if value, ok := params["_meta"]; ok && json.Unmarshal(value, &meta) != nil {
		return "", ErrInvalidFrame
	}
	var key string
	for _, name := range []string{"com.gptadmin/operationID", "com.gptadmin/idempotencyKey"} {
		if value, ok := meta[name]; ok {
			var id string
			if json.Unmarshal(value, &id) != nil || id == "" || len(id) > 200 || strings.TrimSpace(id) != id || key != "" && key != id {
				return "", ErrInvalidFrame
			}
			key = id
		}
	}
	if key == "" || operationwire.Digest(key) {
		return key, nil
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte("paired-mcp/v1\x00"+key))), nil
}

// Parsing rejects duplicate top-level keys; routing and execution must not
// disagree on which method or request ID they saw.
func needsOperationID(line []byte) (bool, error) {
	d := json.NewDecoder(bytes.NewReader(line))
	begin, err := d.Token()
	if err != nil || begin != json.Delim('{') {
		return false, ErrInvalidFrame
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return false, ErrInvalidFrame
		}
		name, ok := key.(string)
		if !ok {
			return false, ErrInvalidFrame
		}
		if _, duplicate := fields[name]; duplicate {
			return false, ErrInvalidFrame
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return false, ErrInvalidFrame
		}
		fields[name] = value
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return false, ErrInvalidFrame
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return false, ErrInvalidFrame
	}
	var version string
	if json.Unmarshal(fields["jsonrpc"], &version) != nil || version != "2.0" {
		return false, ErrInvalidFrame
	}
	rawMethod, hasMethod := fields["method"]
	if !hasMethod {
		// Legitimate downstream response to a server request.
		_, result := fields["result"]
		_, rpcError := fields["error"]
		if _, hasID := fields["id"]; !hasID || result == rpcError {
			return false, ErrInvalidFrame
		}
		return false, nil
	}
	var method string
	if json.Unmarshal(rawMethod, &method) != nil || method == "" {
		return false, ErrInvalidFrame
	}
	if method != "tools/call" {
		return false, nil
	}
	rawID := fields["id"]
	decoder := json.NewDecoder(bytes.NewReader(rawID))
	decoder.UseNumber()
	var id interface{}
	if decoder.Decode(&id) != nil {
		return false, ErrInvalidFrame
	}
	switch id.(type) {
	case string, json.Number:
		return true, nil
	default:
		return false, ErrInvalidFrame
	}
}
