package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
)

func TestExplicitV06NamedReceiverLocalIndependentOwner(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pub, owner, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	who, other, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	subject := originalenvelope.PublicKey(who)
	s := &Server{cfg: Config{IdentityDir: dir}, identity: &security.Identity{ServerID: "qa-executor"}}
	binding := filepath.Join(dir, "binding.json")
	raw, _ := json.Marshal(map[string]string{"executor": "qa-executor", "domain": "qa-domain", "owner_public_key": security.B64(pub)})
	if err := os.WriteFile(binding, raw, 0600); err != nil {
		t.Fatal(err)
	}
	type delivery struct {
		Peer, Task  string
		Carry       authority.V06LocalCarry
		AllowSocket bool
		Expected    error
	}
	var approved *net.UnixConn
	checks := authority.V06LocalServiceAssociation{MeshPeer: "fixture-mesh-peer", Subject: subject,
		CheckLocalUnix:        func(c *net.UnixConn) bool { return approved != nil && approved == c },
		DigestCanonicalRights: sha256.Sum256,
		DecodeCarry: func(payload json.RawMessage) (out authority.V06LocalCarry, err error) {
			err = json.Unmarshal(payload, &out)
			return
		},
	}
	if r, err := s.openV06NamedReceiver("", checks); r != nil || err != nil {
		t.Fatal("default enabled")
	}
	socket := os.Getenv("TMPDIR")
	if socket == "" {
		t.Skip("requires explicit private test scratch")
	}
	short, err := os.MkdirTemp(socket, "qa-v06-s.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(short, "s"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	send := func(c delivery) {
		t.Helper()
		recv, err := s.openV06NamedReceiver(binding, checks)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.DialUnix("unix", nil, l.Addr().(*net.UnixAddr))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		server, err := l.AcceptUnix()
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		approved = nil
		if c.AllowSocket {
			approved = server
		}
		raw, _ := json.Marshal(map[string]any{"peer": c.Peer, "task_id": c.Task, "body": c.Carry})
		if _, err := conn.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err := conn.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		if err := recv.Receive(server); !errors.Is(err, c.Expected) {
			t.Fatalf("%s: received %v want %v", c.Task, err, c.Expected)
		}
	}
	makeCarry := func(version uint64, permissions []originalenvelope.Permission, key ed25519.PrivateKey) authority.V06LocalCarry {
		t.Helper()
		r := originalenvelope.Rights{Domain: "qa-domain", Executor: "qa-executor", Subject: subject, Version: version, Allow: permissions}
		raw, err := originalenvelope.RightsSigningBytes(r)
		if err != nil {
			t.Fatal(err)
		}
		return authority.V06LocalCarry{Recipient: "qa-executor", Version: version, Digest: sha256.Sum256(raw), Rights: originalenvelope.SignedRights{Record: r, Signature: ed25519.Sign(key, raw)}}
	}
	allow := []originalenvelope.Permission{{Tool: "qa", Action: "read"}}
	grant := makeCarry(1, allow, owner)
	wrongTarget := grant
	wrongTarget.Recipient = "other"
	for _, c := range []delivery{
		{checks.MeshPeer, "bad socket", grant, false, authority.ErrDenied},
		{"other peer", "bad peer", grant, true, authority.ErrDenied},
		{checks.MeshPeer, "bad target", wrongTarget, true, authority.ErrDenied},
		{checks.MeshPeer, "bad owner", makeCarry(9, allow, other), true, authority.ErrDenied},
		{checks.MeshPeer, "grant", grant, true, nil},
		{checks.MeshPeer, "revoke", makeCarry(2, nil, owner), true, nil},
		{checks.MeshPeer, "stale", grant, true, authority.ErrStale},
	} {
		send(c)
	}
	store, err := s.openExplicitV06Rights(binding)
	if err != nil {
		t.Fatal(err)
	}
	last, err := store.Read("qa-executor", subject)
	if err != nil || last.CurrentVersion != 2 || len(last.Record.Allow) != 0 {
		t.Fatal("original revocation not retained")
	}
}
