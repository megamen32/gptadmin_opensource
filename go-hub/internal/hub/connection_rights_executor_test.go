package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// signedFleet is a leader, a reader with its own real executor that trusts only
// the signed decisions, and one ordinary OAuth connection.
type signedFleet struct {
	t              *testing.T
	writer, member *Server
	token, dir     string
	entry          *httptest.Server
	slug, context  string
}

func newSignedFleet(t *testing.T, key string) *signedFleet {
	t.Helper()
	writer, member, token, _ := signedConnectionNodes(t)
	f := &signedFleet{t: t, writer: writer, member: member, token: token, dir: t.TempDir()}
	f.entry = httptest.NewServer(member.Handler())
	t.Cleanup(f.entry.Close)
	var source func() string // As in a real node, unless the key is pinned.
	if key == "" {
		source = member.ConnectionRightsKey
	}
	secret := strings.Repeat("w", 32)
	worker := shell.New(shell.Config{Name: "member-a", Token: secret, HubURL: f.entry.URL, ConnectionRightsKey: key, ConnectionRightsSource: source,
		IdentityDir: filepath.Join(f.dir, "identity"), OutboxDir: filepath.Join(f.dir, "outbox"), SpillDir: filepath.Join(f.dir, "spill"),
		DefaultCwd: f.dir, DefaultHome: f.dir, QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, QueueRetry: 50 * time.Millisecond, HeartbeatEnabled: true, HeartbeatInterval: time.Second,
		ExecTimeout: 10, LogLimit: 1024, DisableSelfUpdate: true})
	t.Cleanup(func() { worker.Close() })
	name, identity, err := worker.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	member.mu.Lock()
	delete(member.agents, "shell:member-a") // The shared fixture enrolls a placeholder.
	member.mu.Unlock()
	if err := member.RegisterLocalExecutor(name, identity, secret); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = worker.ListenAndServeContext(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	for deadline := time.Now().Add(15 * time.Second); f.slug == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		member.mu.Lock()
		if a := member.agents["shell:member-a"]; a != nil && a.Status == "online" {
			f.slug = exposedAgentSlug(*a)
		}
		member.mu.Unlock()
	}
	if f.slug == "" {
		t.Fatal("the executor did not come online")
	}
	return f
}

// run sends one marker command through the reader and returns the answer and
// whether the command had an effect.
func (f *signedFleet) run(marker string, comment ...string) (string, bool) {
	f.t.Helper()
	path := filepath.Join(f.dir, marker)
	for range 2 {
		args := map[string]any{"cmd": "echo run >> " + path + " #" + strings.Join(comment, " ")}
		if f.context != "" {
			args["context"] = f.context
		}
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "shell_exec", "arguments": args}})
		r, _ := http.NewRequest(http.MethodPost, f.entry.URL+"/server/"+f.slug+"/mcp", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+f.token)
		r.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			f.t.Fatal(err)
		}
		raw, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if f.context == "" {
			if _, rest, found := strings.Cut(string(raw), `\"context\":\"`); found {
				f.context, _, _ = strings.Cut(rest, `\"`)
				continue
			}
		}
		_, err = os.Stat(path)
		return string(raw), err == nil
	}
	f.t.Fatal("the instructions exchange did not finish")
	return "", false
}

// awaitExecutorContacts waits until the executor has polled or sent a heartbeat
// that many times, so that it has seen what its Hub announces.
func (f *signedFleet) awaitExecutorContacts(count int) {
	f.t.Helper()
	var last float64
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		f.member.mu.Lock()
		seen := f.member.agents["shell:member-a"].LastSeen
		f.member.mu.Unlock()
		if seen != last {
			if last = seen; count == 0 {
				return
			}
			count--
		}
	}
	f.t.Fatal("the executor stopped contacting its Hub")
}

func (f *signedFleet) tick() {
	f.member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, false)
}

// The acceptance condition of the plan, on real parts: with the leader off, an
// allowed command runs and a revoked one does not.
func TestExecutorRunsAllowedAndRefusesRevokedWithLeaderOff(t *testing.T) {
	f := newSignedFleet(t, "")
	stopLeader(f.member)
	if answer, ran := f.run("allowed"); !ran {
		t.Fatalf("allowed command refused with the leader off: %.500s", answer)
	}
	// The reader still believes the connection is live; only the executor has
	// met the revocation.
	bundle, _ := f.writer.connectionRights.current()
	revokeFixtureConnection(t, f.writer)
	f.writer.updateConnectionRights()
	revoked, _ := f.writer.connectionRights.current()
	f.member.connectionRights.mu.Lock()
	f.member.connectionRights.updates = connectionUpdates(recordsOf(revoked), time.Now())
	f.member.connectionRights.mu.Unlock()
	answer, ran := "", true
	for i := 0; ran && i < 40; i++ {
		time.Sleep(250 * time.Millisecond)
		answer, ran = f.run(fmt.Sprintf("stale-hub-%d", i))
	}
	if ran || !strings.Contains(answer, "access_revoked") {
		t.Fatalf("the executor took a stale grant from its Hub: %.500s", answer)
	}
	if bundle.Revision == revoked.Revision {
		t.Fatal("a revocation did not change the signed set")
	}
}

// Replacing hundreds of keys must not stop a connection that keeps its access:
// neither by the size of its commands nor by the room in the executor's memory.
func TestBulkRevocationLeavesOtherConnectionsWorking(t *testing.T) {
	f := newSignedFleet(t, "")
	for wave := range 5 {
		revokeBulkConnections(t, f.writer, fmt.Sprintf("wave-%d", wave), connectionRightsMaxUpdates)
		f.tick()
		if announced := len(f.member.connectionRights.revocations()); announced != connectionRightsMaxUpdates {
			t.Fatalf("the reader announces %d revocations", announced)
		}
		f.awaitExecutorContacts(4)
	}
	// This is the first command of its connection on this executor.
	if answer, ran := f.run("allowed", strings.Repeat("x", 3000)); !ran {
		t.Fatalf("an allowed command stopped after others were revoked: %.500s", answer)
	}
	revokeFixtureConnection(t, f.writer)
	f.tick()
	if answer, ran := f.run("revoked"); ran || !strings.Contains(answer, "unauthorized") {
		t.Fatalf("revoked command: %.500s", answer)
	}
}

// A changed OAUTH_CLIENT_SECRET changes the signing key. The reader takes the
// new set from its leader, and its executor takes the new key from the reader.
func TestExecutorFollowsLeaderWithNewSecret(t *testing.T) {
	f := newSignedFleet(t, "")
	if answer, ran := f.run("before"); !ran {
		t.Fatalf("allowed command refused: %.500s", answer)
	}
	former, _ := f.writer.connectionRights.current()
	f.writer.cfg.OAuthClientSecret = strings.Repeat("n", 32)
	f.writer.updateConnectionRights()
	signed, _ := f.writer.connectionRights.current()
	if err := f.member.acceptConnectionRights(signed, true); err != nil || f.member.ConnectionRightsKey() == former.Key {
		t.Fatalf("the reader kept the former key: %v", err)
	}
	token, err := f.writer.issueOAuthAccessToken("fixture-oauth", f.writer.cfg.MCPResource, "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	f.token = token
	if answer, ran := f.run("after"); !ran {
		t.Fatalf("the executor kept the former key: %.500s", answer)
	}
	// A leader that was cut off with the former secret comes back.
	former.Generation, signed.Generation = 4, 5
	if err := f.member.acceptConnectionRights(signed, false); err != nil {
		t.Fatal(err)
	}
	f.member.cfg.OAuthClientSecret = "neither of them"
	if err := f.member.acceptConnectionRights(former, false); err == nil || f.member.ConnectionRightsKey() != signed.Key {
		t.Fatal("an older set with another key replaced newer decisions")
	}
	former.Generation = 6
	if err := f.member.acceptConnectionRights(former, false); err != nil {
		t.Fatalf("a newer set was refused: %v", err)
	}
}

func TestReaderRefusesRevokedCommandAfterOneHeartbeat(t *testing.T) {
	f := newSignedFleet(t, "")
	if answer, ran := f.run("allowed"); !ran {
		t.Fatalf("allowed command refused: %.500s", answer)
	}
	revokeFixtureConnection(t, f.writer)
	f.tick()
	stopLeader(f.member)
	if answer, ran := f.run("revoked"); ran || !strings.Contains(answer, "unauthorized") {
		t.Fatalf("revoked command: %.500s", answer)
	}
}

func TestExecutorWithForeignKeyRefusesEveryCommand(t *testing.T) {
	signer, err := connectionrights.SigningKey("not the fleet secret")
	if err != nil {
		t.Fatal(err)
	}
	f := newSignedFleet(t, connectionrights.EncodeKey(signer.Public().(ed25519.PublicKey)))
	if answer, ran := f.run("foreign"); ran || !strings.Contains(answer, "access_rights_invalid") {
		t.Fatalf("foreign key: %.500s", answer)
	}
}

func recordsOf(bundle connectionRightsBundle) connectionRecords {
	records := connectionRecords{}
	for _, record := range bundle.Records {
		records[record.Record.Subject] = record
	}
	return records
}
