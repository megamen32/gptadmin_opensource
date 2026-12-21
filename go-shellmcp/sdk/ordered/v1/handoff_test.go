package ordered_test

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/server"
	ordered "github.com/megamen32/gptadmin/go-shellmcp/sdk/ordered/v1"
)

func TestOrderedSDKHandoff(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("isolated POSIX command")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	id, err := security.LoadIdentity(dir, "fixture-executor")
	if err != nil {
		t.Fatal(err)
	}
	key := func() ed25519.PrivateKey {
		_, k, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	owner, legacy, first, second := key(), key(), key(), key()
	roster, err := ordered.SignRoster(ordered.Roster{Owner: "owner", Executor: id.ServerID, Version: 1, SilenceSeconds: 1,
		Coordinators: []ordered.Coordinator{
			{ID: "primary", PublicKey: first.Public().(ed25519.PublicKey)},
			{ID: "backup", PublicKey: second.Public().(ed25519.PublicKey), Priority: 1},
		}}, owner)
	if err != nil {
		t.Fatal(err)
	}
	policy := authority.Policy{Owner: "owner", Executor: id.ServerID, Subject: "client", Version: 1, Rights: []string{"shell.exec"}}
	msg, err := authority.PolicySigningBytes(policy)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, v any) string {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	bundle := write("signed.json", map[string]any{"policy": authority.SignedPolicy{Record: policy, Signature: ed25519.Sign(owner, msg)}, "roster": roster})
	config := write("authority.json", map[string]any{"owner": "owner", "executor": id.ServerID, "subject": "client",
		"owner_public_key": security.B64(owner.Public().(ed25519.PublicKey)), "coordinators": []string{"primary", "backup"},
		"legacy_coordinator": "primary", "signed_state_file": bundle})
	s := server.New(server.Config{Addr: "127.0.0.1:0", IdentityDir: dir, SpillDir: dir, LogLimit: 8192, ExecTimeout: 5,
		HubPublicKey: security.B64(legacy.Public().(ed25519.PublicKey)), NonceTTL: time.Minute, LocalAuthorityConfig: config})
	defer s.Close()
	handler := s.Handler()
	hs := httptest.NewTLSServer(handler)
	defer hs.Close()
	roots := x509.NewCertPool()
	roots.AddCert(hs.Certificate())
	client := func(origin, name string, k ed25519.PrivateKey) *ordered.Client {
		t.Helper()
		c, err := ordered.NewClient(ordered.Config{Origin: origin, RootCAs: roots, Owner: "owner", Executor: id.ServerID,
			Subject: "client", Coordinator: name, RosterVersion: 1, LegacyKey: legacy, CoordinatorKey: k})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	primary, backup := client(hs.URL, "primary", first), client(hs.URL, "backup", second)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	log := filepath.Join(dir, "effects")
	command := func(mark string) ordered.Command {
		return ordered.Command{Cmd: fmt.Sprintf("printf %s >> %q", mark, log)}
	}
	run := func(c *ordered.Client, op ordered.Operation, mark string, status int, epoch uint64) {
		t.Helper()
		r, err := c.Exec(ctx, op, command(mark))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Response.Body.Close()
		body, err := io.ReadAll(r.Response.Body)
		if err != nil || r.Response.StatusCode != status || r.Operation.ID != op.ID || r.Operation.Epoch != epoch {
			t.Fatalf("%s: status %d op %+v body %s err %v", mark, r.Response.StatusCode, r.Operation, body, err)
		}
	}
	initial := ordered.NewOperation(0)
	run(primary, initial, "A", 200, 1)
	run(backup, ordered.NewOperation(1), "early", 403, 1)
	time.Sleep(time.Second)
	run(backup, ordered.NewOperation(0), "B", 200, 2)
	// A completed operation cannot be reused to take back authority.
	run(primary, initial, "A", 409, 2)
	run(backup, ordered.NewOperation(2), "b", 200, 2)

	// Hold a signed request in transit. HTTP returns the executor's original
	// conflict without the SDK's authenticated TLS epoch correction.
	arrived, release := make(chan struct{}), make(chan struct{})
	delayed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		close(arrived)
		select {
		case <-release:
			handler.ServeHTTP(w, req)
		case <-ctx.Done():
		}
	}))
	t.Cleanup(delayed.Close)
	lagging := client(delayed.URL, "backup", second)
	result := make(chan error, 1)
	go func() {
		r, err := lagging.Exec(ctx, ordered.NewOperation(2), command("late"))
		if err == nil {
			defer r.Response.Body.Close()
			var conflict struct {
				Epoch uint64 `json:"authority_epoch"`
			}
			if json.NewDecoder(r.Response.Body).Decode(&conflict) != nil || r.Response.StatusCode != 409 || conflict.Epoch != 3 {
				err = fmt.Errorf("delayed command: %s epoch %d", r.Response.Status, conflict.Epoch)
			}
		}
		result <- err
	}()
	select {
	case <-arrived:
	case err := <-result:
		t.Fatalf("request never arrived: %v", err)
	}
	run(primary, ordered.NewOperation(1), "C", 200, 3)
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(log); err != nil || string(got) != "ABbC" {
		t.Fatalf("effects %q: %v", got, err)
	}
}
