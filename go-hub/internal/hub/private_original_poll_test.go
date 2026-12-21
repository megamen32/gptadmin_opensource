package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	shellruntime "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestPrivateOriginalPollUsesSettledLocalSealedOfferOnly(t *testing.T) {
	// A private system configuration can hide even the absence of a registration.
	// Give the fixture empty trust roots rather than ignoring a failed proof.
	if runtime.GOOS == "linux" {
		for _, root := range []string{"/etc/gptadmin/sequence-v1", "/run/gptadmin/sequence-v1"} {
			if _, err := os.Lstat(root + "/fixture.json"); !errors.Is(err, os.ErrPermission) {
				continue
			}
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("unshare", "-Urm", "--propagation", "private", "sh", "-ec", `
mount -t tmpfs tmpfs /etc
mount -t tmpfs tmpfs /run
exec "$1" -test.run "^$2$"`, "sh", binary, t.Name())
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("isolated poll: %v: %s", err, out)
			}
			return
		}
	}
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	alphaToken, betaToken := strings.Repeat("a", 32), strings.Repeat("b", 32)
	var alphaIdentity map[string]string
	for _, item := range []struct{ name, token string }{{"alpha", alphaToken}, {"beta", betaToken}} {
		executor := shellruntime.New(shellruntime.Config{Name: item.name, IdentityDir: t.TempDir(), DisableSelfUpdate: true})
		name, identity, err := executor.LocalIdentity()
		if err != nil || name != item.name {
			t.Fatalf("real executor identity unavailable: %v", err)
		}
		if name == "alpha" {
			alphaIdentity = identity
		}
		if err := s.RegisterLocalExecutor(name, identity, item.token); err != nil {
			t.Fatal(err)
		}
	}
	owner, err := s.ensureTaskOwnerLocked()
	if err != nil {
		t.Fatal(err)
	}
	original := []byte("opaque pre-settled transport fixture; no execution")
	digest := sha256.Sum256(original)
	job := &shellJob{OwnerID: owner, CreatedAt: nowFloat(), ID: "private-alpha-receipt", Server: "alpha", ReceiptTarget: "shell:alpha", LocalExecutor: s.localShellIdentityLocked("shell:alpha"), ToolName: "shell_exec", Status: "queued", RequestKey: "private-orig-fixture", originalCommand: original}
	if _, err := s.reserveDurableTaskRequest(job.RequestKey, "fixture-native"); err != nil {
		t.Fatal(err)
	}
	s.shellJobs[job.ID] = job
	if err := s.saveTaskStateLocked(job.ID); err != nil {
		t.Fatal(err)
	}
	// Exercise the real public router. Neither header nor existing dormant query
	// flag can read this locally settled job through the ordinary queue.
	q := url.Values{"timeout": {"1"}, "durable_accept": {"1"}, "protected_output": {"1"}, "original_command_v1": {"1"}}
	for k, v := range alphaIdentity {
		q.Set(k, v)
	}
	r := httptest.NewRequest(http.MethodGet, "/queue/alpha?"+q.Encode(), nil)
	r.Header.Set("Authorization", "Bearer "+alphaToken)
	r.Header.Set("X-GPTAdmin-Private-Original-Queue", "1")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if bytes.Contains(w.Body.Bytes(), original) || bytes.Contains(w.Body.Bytes(), []byte("\"original_command\"")) {
		t.Fatal("ordinary HTTP router received a private offer")
	}
	expectDenied := func(p privateOriginalPoll) {
		t.Helper()
		if got, err := p(context.Background()); !errors.Is(err, errPrivateOriginalPoll) || len(got.Envelope) != 0 || got.ReceiptID != "" {
			t.Fatalf("refusal exposed an offer: %v", err)
		}
	}
	expectDenied(s.newPrivateOriginalPoll("beta", betaToken, job.ID, digest))
	expectDenied(s.newPrivateOriginalPoll("alpha", betaToken, job.ID, digest))
	expectDenied(s.newPrivateOriginalPoll("alpha", alphaToken, job.ID, sha256.Sum256([]byte("other original"))))
	// A private poll reads the authoritative sealed row, not the public queue,
	// an in-memory synthetic callback, or a stale plaintext cache.
	delete(s.shellJobs, job.ID)
	poll := s.newPrivateOriginalPoll("alpha", alphaToken, job.ID, digest)
	got, err := poll(context.Background())
	if err != nil || got.ReceiptID != job.ID || !bytes.Equal(got.Envelope, original) {
		t.Fatalf("registered local poll did not recover its stored opaque offer: %v", err)
	}
	got.Envelope[0] ^= 0xff
	again, err := poll(context.Background())
	if err != nil || !bytes.Equal(again.Envelope, original) {
		t.Fatal("caller changed settled stored bytes")
	}
	state, err := s.readTaskRecords(job.ID)
	if err != nil || state.Shell[job.ID].Status != "queued" || state.Shell[job.ID].StartedAt != 0 {
		t.Fatal("poll executed, acknowledged, or advanced the persisted Job")
	}
	var attempts atomic.Int64
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer sink.Close()
	s.memberQuorumHubs.Set([]string{sink.URL})
	expectDenied(poll)
	if attempts.Load() != 0 {
		t.Fatal("private poll contacted a member")
	}
	// Prove the loopback sink is live, separately from the private poll.
	resp, err := sink.Client().Get(sink.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if attempts.Load() != 1 {
		t.Fatal("offline sink negative control was not observed")
	}
	s.memberQuorumHubs.Clear()
	s.cfg.QuorumConfigFile = "must-not-open-fixture"
	expectDenied(poll)
	s.cfg.QuorumConfigFile = ""
	s.cfg.OrderedConfigFile = "must-not-open-fixture"
	expectDenied(poll)
}
