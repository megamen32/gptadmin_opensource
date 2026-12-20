package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

type invitation struct {
	Version int    `json:"version"`
	Host    string `json:"host"`
	Guest   string `json:"guest"`
	Target  string `json:"target"`
	Nonce   string `json:"nonce"`
	Expires int64  `json:"expires_ms"`
}

var peerID = regexp.MustCompile(`^[a-f0-9]{64}$`)
var servicePath = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}/[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
var invalidPair = errors.New("invalid_or_expired_invitation")

func printPairError(err error) {
	_ = json.NewEncoder(os.Stderr).Encode(map[string]string{"error": err.Error()})
}

// Each short compound encodes ten bits of the authenticated transcript.
func pairWords(ticket string) []string {
	first := strings.Fields("sun moon rain oak pine red blue gold sea star sand snow rock lake bird wind ice mist fire sky dawn hill moss wave fern ash rose clay pearl fox elm dusk")
	last := strings.Fields("light stone bloom leaf wood bank crest bell shore gate field point peak trail fall brook bird heart land tree wing cloud shell bridge mill horn spring path house port sail hill")
	sum := sha256.Sum256([]byte("bezhands/pair/v1\x00" + ticket))
	words := make([]string, 3)
	for i := range words {
		words[i] = first[sum[i*2]&31] + last[sum[i*2+1]&31]
	}
	return words
}

func meshPair(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) < 3 {
		return invalidPair
	}
	socket := os.Getenv("GPTADMIN_MESH_CORE_SOCKET")
	client, err := meshcore.New(socket)
	if err != nil {
		return errors.New("mesh_socket_required")
	}
	status, err := client.Status(ctx)
	var self string
	if err != nil || json.Unmarshal(status["node_id"], &self) != nil || !peerID.MatchString(self) {
		return errors.New("mesh_identity_unavailable")
	}
	emit := func(key string, value any) error {
		if args[2] == "json" {
			return json.NewEncoder(out).Encode(map[string]any{key: value})
		}
		if words, ok := value.([]string); ok {
			value = strings.Join(words, " ")
		}
		_, err := fmt.Fprintln(out, value)
		return err
	}
	var ticket string
	if args[0] == "invite" && len(args) == 7 {
		ttl, err := strconv.Atoi(args[6])
		if err != nil || ttl < 1 || ttl > 86400 || !servicePath.MatchString(args[3]) || !peerID.MatchString(args[4]) || args[4] == self || !filepath.IsAbs(args[5]) {
			return invalidPair
		}
		nonce, err := meshRequestID()
		if err != nil {
			return err
		}
		expires := time.Now().Add(time.Duration(ttl) * time.Second)
		inv := invitation{1, self, args[4], args[3], nonce, expires.UnixMilli()}
		raw, err := json.Marshal(inv)
		if err != nil {
			return err
		}
		ticket = base64.RawURLEncoding.EncodeToString(raw)
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: args[5], Net: "unix"})
		if err != nil {
			return errors.New("pair_socket_unavailable")
		}
		defer listener.Close()
		if err := os.Chmod(args[5], 0600); err != nil {
			return err
		}
		stop := context.AfterFunc(ctx, func() { listener.Close() })
		defer stop()
		if err := listener.SetDeadline(expires); err != nil {
			return err
		}
		if args[2] == "json" {
			err = json.NewEncoder(out).Encode(map[string]any{"invitation": ticket, "target": inv.Target, "expires_ms": inv.Expires})
		} else {
			_, err = fmt.Fprintf(out, "%s\n%s until %s\n", ticket, inv.Target, expires.UTC().Format(time.RFC3339Nano))
		}
		if err != nil {
			return err
		}
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return invalidPair
			}
			accepted, err := acceptPair(conn, inv, ticket, expires)
			conn.Close()
			if err != nil {
				return err
			}
			if accepted {
				break
			}
		}
	} else if args[0] == "pair" && len(args) == 3 {
		raw, err := io.ReadAll(io.LimitReader(in, 2049))
		if err != nil || len(raw) > 2048 {
			return invalidPair
		}
		ticket = strings.TrimSpace(string(raw))
		data, err := base64.RawURLEncoding.Strict().DecodeString(ticket)
		var inv invitation
		if err != nil || json.Unmarshal(data, &inv) != nil || inv.Version != 1 || inv.Guest != self || inv.Host == self || !peerID.MatchString(inv.Host) || !peerID.MatchString(inv.Nonce) || !servicePath.MatchString(inv.Target) || inv.Expires <= time.Now().UnixMilli() {
			return invalidPair
		}
		id, err := meshRequestID()
		if err != nil {
			return err
		}
		reply, err := client.Send(ctx, meshcore.SendRequest{Peer: inv.Host, Service: "bezhands-pair", TaskID: id, Body: ticket})
		var words []string
		if err != nil || json.Unmarshal(reply, &words) != nil || len(words) != 3 || strings.Join(words, " ") != strings.Join(pairWords(ticket), " ") || time.Now().UnixMilli() >= inv.Expires {
			return invalidPair
		}
		if err := savePair(args[1], socket, inv); err != nil {
			return err
		}
	} else {
		return invalidPair
	}
	return emit("words", pairWords(ticket))
}

func acceptPair(conn net.Conn, inv invitation, ticket string, expires time.Time) (bool, error) {
	deadline := time.Now().Add(2 * time.Second)
	if expires.Before(deadline) {
		deadline = expires
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return false, err
	}
	var env struct {
		Peer string `json:"peer"`
		Body string `json:"body"`
	}
	data, err := io.ReadAll(io.LimitReader(conn, 4097))
	if err != nil || len(data) > 4096 || json.Unmarshal(data, &env) != nil || env.Peer != inv.Guest || env.Body != ticket || time.Now().UnixMilli() >= inv.Expires {
		_, _ = io.WriteString(conn, "null")
		return false, nil
	}
	return true, json.NewEncoder(conn).Encode(pairWords(ticket))
}

func savePair(dir, socket string, inv invitation) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	path := "connections/" + inv.Target + ".json"
	if err := root.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]string{"mesh_socket": socket, "peer": inv.Host})
	if err != nil {
		return err
	}
	tmp := path + "." + inv.Nonce
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("pair_storage_unavailable")
	}
	defer root.Remove(tmp)
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.New("pair_storage_unavailable")
	}
	if err := root.Link(tmp, path); err != nil {
		info, statErr := root.Lstat(path)
		if statErr == nil && info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0 && info.Size() == int64(len(raw)) {
			if current, e := root.ReadFile(path); e == nil && bytes.Equal(current, raw) {
				return nil
			}
		}
		return errors.New("connection_conflict")
	}
	return nil
}
