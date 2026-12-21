package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
)

func TestStandaloneSignedAuthorityGatesRealExecBeforeDispatch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("isolated POSIX diagnostic")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	identity, err := security.LoadIdentity(dir, "fixture-executor")
	if err != nil {
		t.Fatal(err)
	}
	ownerPub, ownerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	oldPub, oldKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, wrongKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(dir, "signed-state.json")
	config := filepath.Join(dir, "authority.json")
	effect := filepath.Join(dir, "effect-log")
	write := func(path string, data any) {
		t.Helper()
		value, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, value, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	files := t.TempDir()
	dest := filepath.Join(files, "target")
	if err := os.WriteFile(dest, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	write(config, map[string]any{"owner": "owner", "executor": identity.ServerID, "subject": "client",
		"owner_public_key": security.B64(ownerPub), "coordinators": []string{"old-coordinator", "next-coordinator"},
		"legacy_coordinator": "old-coordinator", "signed_state_file": bundle, "ordered_file_root": files})
	policy := authority.Policy{Owner: "owner", Executor: identity.ServerID, Subject: "client", Version: 1, Rights: []string{"shell.exec"}}
	fence := authority.Fence{Owner: "owner", Executor: identity.ServerID, Coordinator: "old-coordinator", Epoch: 1}
	publish := func() {
		t.Helper()
		p, err := authority.PolicySigningBytes(policy)
		if err != nil {
			t.Fatal(err)
		}
		f, err := authority.FenceSigningBytes(fence)
		if err != nil {
			t.Fatal(err)
		}
		write(bundle, map[string]any{"policy": authority.SignedPolicy{Record: policy, Signature: ed25519.Sign(ownerKey, p)},
			"fence": authority.SignedFence{Record: fence, Signature: ed25519.Sign(ownerKey, f)}})
	}
	publish()
	cfg := Config{Addr: "127.0.0.1:0", Token: "legacy-fixture", IdentityDir: dir, SpillDir: dir, LogLimit: 8192, ExecTimeout: 5,
		HubPublicKey: security.B64(oldPub), NonceTTL: time.Minute, LocalAuthorityConfig: config, InspectRoots: []string{files}}
	s := New(cfg)
	defer s.Close()
	hs := httptest.NewServer(s.Handler())
	defer hs.Close()
	var nonceSeq atomic.Int64
	issue := strconv.FormatInt(time.Now().Unix(), 10)
	send := func(base, path string, n int, key ed25519.PrivateKey, epoch uint64, want int) {
		t.Helper()
		id := "t1_" + issue + "_" + fmt.Sprintf("%032x", n)
		if _, err := hex.DecodeString(id[len(id)-32:]); err != nil {
			t.Fatal(err)
		}
		payload := map[string]any{"cmd": fmt.Sprintf("printf x >> %q", effect), "authority_epoch": epoch, "authority_request_id": id}
		if path == "/file/replace-ordered" {
			delete(payload, "cmd")
			payload["path"] = dest
			payload["expected_sha256"] = transferDigest([]byte("before"))
			payload["data_base64"] = []byte("after")
		}
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if key == nil {
			req.Header.Set("Authorization", "Bearer legacy-fixture")
		} else {
			stamp := strconv.FormatInt(time.Now().Unix(), 10)
			nonce := fmt.Sprintf("standalone-fixture-%d", nonceSeq.Add(1))
			sig := ed25519.Sign(key, security.Canonical(http.MethodPost, path, stamp, nonce, body))
			req.Header.Set("X-GPTAdmin-Timestamp", stamp)
			req.Header.Set("X-GPTAdmin-Nonce", nonce)
			req.Header.Set("X-GPTAdmin-Signature", security.B64(sig))
		}
		resp, err := hs.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s epoch %d: HTTP %d, want %d", path, epoch, resp.StatusCode, want)
		}
	}
	send(hs.URL, "/exec", 1, oldKey, 1, http.StatusOK)
	send(hs.URL, "/exec", 1, oldKey, 1, http.StatusConflict)
	reopened := New(cfg)
	defer reopened.Close()
	restarted := httptest.NewServer(reopened.Handler())
	defer restarted.Close()
	send(restarted.URL, "/exec", 1, oldKey, 1, http.StatusConflict)

	send(hs.URL, "/exec", 2, wrongKey, 1, http.StatusUnauthorized)
	send(hs.URL, "/exec", 3, nil, 1, http.StatusUnauthorized)
	send(hs.URL, "/exec/live", 4, oldKey, 1, http.StatusForbidden)
	const replace = "/file/replace-ordered"
	send(hs.URL, replace, 10, oldKey, 1, http.StatusForbidden)
	policy.Version++
	policy.Rights = []string{authority.OrderedFileReplaceRight}
	publish()
	send(hs.URL, replace, 11, oldKey, 1, http.StatusOK)
	send(hs.URL, replace, 11, oldKey, 1, http.StatusConflict)
	send(hs.URL, replace, 12, oldKey, 1, http.StatusConflict)
	if data, err := os.ReadFile(dest); err != nil || string(data) != "after" {
		t.Fatalf("ordered replacement %q: %v", data, err)
	}
	if err := os.WriteFile(dest, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	send(hs.URL, replace, 13, wrongKey, 1, http.StatusUnauthorized)
	send(hs.URL, replace, 14, nil, 1, http.StatusUnauthorized)
	dest = bundle
	send(hs.URL, replace, 15, oldKey, 1, http.StatusForbidden)
	dest = filepath.Join(files, "target")
	policy.Version++
	policy.Rights = []string{"file.read"}
	publish()
	send(hs.URL, "/exec", 5, oldKey, 1, http.StatusForbidden)
	policy.Version++
	policy.Rights = nil
	publish()
	send(hs.URL, "/exec", 6, oldKey, 1, http.StatusForbidden)
	send(hs.URL, replace, 16, oldKey, 1, http.StatusForbidden)
	policy.Version++
	policy.Rights = []string{"shell.exec", authority.OrderedFileReplaceRight}
	fence.Epoch++
	fence.Coordinator = "next-coordinator"
	publish()
	send(hs.URL, "/exec", 7, oldKey, 1, http.StatusForbidden)
	send(hs.URL, "/exec", 8, oldKey, 2, http.StatusForbidden)
	send(hs.URL, replace, 17, oldKey, 1, http.StatusForbidden)
	if data, err := os.ReadFile(dest); err != nil || string(data) != "before" {
		t.Fatalf("refused replacement changed file %q: %v", data, err)
	}
	cfg.LocalAuthorityConfig = filepath.Join(dir, "missing.json")
	bad := New(cfg)
	defer bad.Close()
	unavailable := httptest.NewServer(bad.Handler())
	defer unavailable.Close()
	send(unavailable.URL, "/exec", 9, oldKey, 1, http.StatusServiceUnavailable)
	missingIdentity := t.TempDir()
	if err := os.Chmod(missingIdentity, 0700); err != nil {
		t.Fatal(err)
	}
	cfg.IdentityDir = missingIdentity
	cfg.LocalAuthorityConfig = filepath.Join(missingIdentity, "authority.json")
	noIdentity := New(cfg)
	defer noIdentity.Close()
	notEnrolled := httptest.NewServer(noIdentity.Handler())
	defer notEnrolled.Close()
	send(notEnrolled.URL, "/exec", 10, oldKey, 1, http.StatusServiceUnavailable)
	if _, err := os.Lstat(filepath.Join(missingIdentity, "shellmcp_ed25519")); !os.IsNotExist(err) {
		t.Fatal("opt-in silently bootstrapped a new identity key")
	}

	if raw, err := os.ReadFile(effect); err != nil || string(raw) != "x" {
		t.Fatalf("expected exactly one side effect; got %q (%v)", raw, err)
	}
}
