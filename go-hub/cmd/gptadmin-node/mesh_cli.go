package main

import (
	"context"
	"crypto/rand"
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

func printMeshStatus(command string, err error) {
	status := map[string]any{"command": command, "ok": err == nil}
	if err != nil {
		// Raw transport and filesystem errors can include private connection data.
		switch err.Error() {
		case "mesh_socket_required", "mesh_identity_unavailable", "pair_socket_unavailable",
			"invalid_or_expired_invitation", "pair_storage_unavailable", "connection_conflict":
			status["error"] = err.Error()
		default:
			status["error"] = "connection_failed"
		}
	}
	_ = json.NewEncoder(os.Stderr).Encode(status)
}

type directKeyFiles struct {
	Private string `json:"private_key_file"`
	Peer    string `json:"peer_public_key_file"`
}

func meshStdio(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	if len(args) != 3 {
		return errors.New("expected mesh socket, peer and service")
	}
	// Keep the three arguments expected by the node's JSON status dispatcher.
	if args[0] == "--private" {
		var route struct {
			directKeyFiles
			PeerID  string `json:"peer"`
			Service string `json:"service"`
		}
		if json.Unmarshal([]byte(args[2]), &route) != nil {
			return mesh.ErrDirectDenied
		}
		keys, err := loadDirectKeys(route.directKeyFiles)
		if err != nil || mesh.PrivateStdio(ctx, args[1], route.PeerID, route.Service, keys, input, output) != nil {
			return mesh.ErrDirectDenied
		}
		return nil
	}
	return mesh.Stdio(ctx, args[0], args[1], args[2], input, output)
}

func savePairConfirmation(config, peer, target string, words, tools []string, expires time.Time) error {
	root, err := os.OpenRoot(config)
	if err != nil {
		return err
	}
	defer root.Close()
	const dir = "direct-mcp"
	if err := root.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := root.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("pair_storage_unavailable")
	}
	tmp := dir + "/.pair-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	if tools == nil {
		tools = []string{}
	}
	err = json.NewEncoder(f).Encode(map[string]any{
		"peer": peer, "target": target, "words": words, "expires_ms": expires.UnixMilli(), "tools": tools,
	})
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.New("pair_storage_unavailable")
	}
	return root.Rename(tmp, dir+"/pair-confirmation.json")
}

func meshPair(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	socket := os.Getenv("GPTADMIN_MESH_CORE_SOCKET")
	invalid := errors.New("invalid_or_expired_invitation")
	var words []string
	var offer mesh.PairOffer
	var err error
	switch {
	case (len(args) == 7 || len(args) == 8) && args[0] == "invite":
		ttl, e := strconv.Atoi(args[6])
		if e != nil || (len(args) == 8 && json.Unmarshal([]byte(args[7]), &offer) != nil) {
			return invalid
		}
		var expiry time.Time
		words, err = mesh.InviteWithOffer(ctx, socket, args[3], args[4], args[5], ttl, offer, func(ticket string, expires time.Time) error {
			expiry = expires
			if args[2] == "json" {
				event := map[string]any{
					"command": "invite", "ok": true, "event": "invitation",
					"invitation": ticket, "target": args[3], "expires_ms": expires.UnixMilli(),
				}
				if len(offer.Tools) != 0 {
					event["requested"] = offer
				}
				return json.NewEncoder(out).Encode(event)
			}
			_, e := fmt.Fprintf(out, "%s\n%s until %s\n", ticket, args[3], expires.UTC().Format(time.RFC3339Nano))
			return e
		})
		if err == nil && savePairConfirmation(args[1], args[4], args[3], words, offer.Tools, expiry) != nil {
			return errors.New("pair_storage_unavailable")
		}
	case len(args) == 3 && args[0] == "pair":
		raw, e := io.ReadAll(io.LimitReader(in, 2049))
		if e != nil {
			return invalid
		}
		var conn mesh.Connection
		conn, words, err = mesh.Pair(ctx, socket, string(raw))
		if err == nil {
			offer = conn.Requested()
			err = conn.Save(args[1])
		}
	default:
		return invalid
	}
	if err != nil {
		return err
	}
	if args[2] == "json" {
		event := map[string]any{
			"command": args[0], "ok": true, "event": "paired", "words": words,
		}
		if len(offer.Tools) != 0 {
			event["requested"] = offer
		}
		return json.NewEncoder(out).Encode(event)
	}
	if len(offer.Tools) != 0 {
		if _, err := fmt.Fprintf(out, "Requested only: tools=%q read_roots=%q write_roots=%q\n", offer.Tools, offer.ReadRoots, offer.WriteRoots); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintln(out, strings.Join(words, " "))
	return err
}
