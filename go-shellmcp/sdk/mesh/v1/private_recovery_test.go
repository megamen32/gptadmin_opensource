//go:build !windows

package mesh_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mesh "github.com/megamen32/gptadmin/go-shellmcp/sdk/mesh/v1"
)

// Only the MeshD router is a fixture. The two SDK endpoints own all keys,
// encryption, MCP dispatch, filesystem effects and receipt storage.
func TestPrivateRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	guest, host := strings.Repeat("a", 64), strings.Repeat("b", 64)
	const service = "editor"
	// Keep Unix socket names below sun_path even under the CI checkout.
	dir, err := os.MkdirTemp("", "p")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	listen := func(name string) *net.UnixListener {
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, name), Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	endpoint := listen("mcp")
	type envelope struct {
		Peer    string          `json:"peer"`
		Service string          `json:"service"`
		ID      string          `json:"task_id"`
		Body    json.RawMessage `json:"body"`
	}
	wire := make(chan envelope, 1)
	drop := make(chan bool, 1)
	router := func(id string) string {
		l := listen(id[:1])
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"node_id":%q}`, id)
		})
		mux.HandleFunc("POST /v1/send", func(w http.ResponseWriter, r *http.Request) {
			var req envelope
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Peer != host || req.Service != service {
				t.Error("bad route")
				w.WriteHeader(400)
				return
			}
			wire <- req
			req.Peer = id
			conn, err := net.DialUnix("unix", nil, endpoint.Addr().(*net.UnixAddr))
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			if json.NewEncoder(conn).Encode(req) != nil || conn.CloseWrite() != nil {
				t.Error("delivery failed")
				return
			}
			reply, err := io.ReadAll(conn)
			if err != nil {
				t.Error(err)
				return
			}
			if <-drop {
				if !json.Valid(reply) {
					t.Error("expected committed reply before loss")
				}
				w.WriteHeader(502)
				return
			}
			w.Write(reply)
		})
		srv := &http.Server{Handler: mux}
		go srv.Serve(l)
		t.Cleanup(func() { srv.Close() })
		return l.Addr().String()
	}
	client, server := router(guest), router(host)
	key := func() *ecdh.PrivateKey {
		k, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	a, b := key(), key()
	keys := mesh.DirectKeys{LocalPrivate: a, PeerPublic: b.PublicKey()}
	roots := []string{t.TempDir()}
	path := filepath.Join(roots[0], "counter")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := mesh.Config{Name: "qa", IdentityDir: t.TempDir(), InspectRoots: roots}
	start := func() *mesh.Node {
		n := mesh.NewNode(server, cfg)
		grant := mesh.DirectGrant{ApprovalID: "qa", Tools: []string{"file_editor"}, ReadRoots: roots, WriteRoots: roots}
		if err := n.GrantPrivateDirect(ctx, guest, service, grant, mesh.DirectKeys{LocalPrivate: b, PeerPublic: a.PublicKey()}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	node := start()
	defer func() { node.Close() }()
	operation := strings.Repeat("c", 64)
	call := func(id int, replacement string, lose bool, denied bool) string {
		t.Helper()
		drop <- lose
		input := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"_meta":{"com.gptadmin/operationID":%q},"name":"file_editor","arguments":{"action":"str_replace","path":%q,"old_text":"x","new_text":%q}}}`, id, operation, path, replacement)
		result := make(chan error, 1)
		go func(n *mesh.Node) {
			endpoint.SetDeadline(time.Now().Add(4 * time.Second))
			conn, err := endpoint.AcceptUnix()
			if err == nil {
				err = n.ServePairedRequest(ctx, service, conn)
			}
			result <- err
		}(node)
		var out bytes.Buffer
		err := mesh.PrivateStdio(ctx, client, host, service, keys, strings.NewReader(input), &out)
		serverErr := <-result
		if denied && !errors.Is(serverErr, mesh.ErrDirectDenied) || !denied && serverErr != nil {
			t.Fatalf("receiver: %v; client: %v", serverErr, err)
		}
		req := <-wire
		if req.ID != operation || len(req.Body) == 0 || req.Body[0] != '"' || bytes.Contains(req.Body, []byte(path)) {
			t.Fatal("expected private delivery with original operation ID")
		}
		if lose || denied {
			if err == nil || !strings.Contains(err.Error(), "task_outcome_unknown (operationID="+operation+")") || out.Len() != 0 {
				t.Fatalf("expected unknown with recovery key: %v %s", err, out.String())
			}
		} else {
			var reply struct {
				ID     int
				Result *struct {
					Content []json.RawMessage
					IsError bool
				}
				Error *struct{ Message string }
			}
			if err != nil || json.Unmarshal(out.Bytes(), &reply) != nil || reply.ID != id {
				t.Fatalf("bad reply: %v %s", err, out.String())
			}
			if replacement == "x!" {
				if reply.Result == nil || reply.Result.IsError || len(reply.Result.Content) == 0 {
					t.Fatalf("missing receipt: %s", out.String())
				}
			} else if reply.Error == nil || reply.Error.Message != "idempotency_conflict" {
				t.Fatalf("expected conflict: %s", out.String())
			}
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "x!" {
			t.Fatalf("expected exactly one edit: %q %v", got, err)
		}
		return string(req.Body)
	}
	first := call(1, "x!", true, false)
	if err := node.Close(); err != nil {
		t.Fatal(err)
	}
	node = start()
	if call(1, "x!", false, false) == first {
		t.Fatal("ciphertext reused")
	}
	call(2, "x!", false, false)
	call(3, "changed", false, false)
	keys.LocalPrivate = key()
	call(4, "x!", false, true)
	keys.LocalPrivate = a
	node.RevokeDirect(guest, service)
	call(5, "x!", false, true)
}
