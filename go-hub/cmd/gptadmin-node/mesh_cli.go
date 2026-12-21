package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	mesh "github.com/megamen32/gptadmin/go-shellmcp/sdk/mesh/v1"
)

func printPairError(err error) {
	_ = json.NewEncoder(os.Stderr).Encode(map[string]string{"error": err.Error()})
}

func meshStdio(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	if len(args) != 3 {
		return errors.New("expected mesh socket, peer and service")
	}
	return mesh.Stdio(ctx, args[0], args[1], args[2], input, output)
}

func meshPair(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	socket := os.Getenv("GPTADMIN_MESH_CORE_SOCKET")
	invalid := errors.New("invalid_or_expired_invitation")
	var words []string
	var err error
	switch {
	case len(args) == 7 && args[0] == "invite":
		ttl, e := strconv.Atoi(args[6])
		if e != nil {
			return invalid
		}
		words, err = mesh.Invite(ctx, socket, args[3], args[4], args[5], ttl, func(ticket string, expires time.Time) error {
			if args[2] == "json" {
				return json.NewEncoder(out).Encode(map[string]any{"invitation": ticket, "target": args[3], "expires_ms": expires.UnixMilli()})
			}
			_, e := fmt.Fprintf(out, "%s\n%s until %s\n", ticket, args[3], expires.UTC().Format(time.RFC3339Nano))
			return e
		})
	case len(args) == 3 && args[0] == "pair":
		raw, e := io.ReadAll(io.LimitReader(in, 2049))
		if e != nil {
			return invalid
		}
		var conn mesh.Connection
		conn, words, err = mesh.Pair(ctx, socket, string(raw))
		if err == nil {
			err = conn.Save(args[1])
		}
	default:
		return invalid
	}
	if err != nil {
		return err
	}
	if args[2] == "json" {
		return json.NewEncoder(out).Encode(map[string]any{"words": words})
	}
	_, err = fmt.Fprintln(out, strings.Join(words, " "))
	return err
}
