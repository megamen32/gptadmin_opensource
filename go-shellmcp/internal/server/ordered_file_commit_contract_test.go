package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func TestOrderedCommitFencesRealLocalCASButDirectAddressedDoesNotNeedWriter(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("real shell fixture uses POSIX /bin/sh")
	}
	state := t.TempDir()
	if err := os.Chmod(state, 0700); err != nil {
		t.Fatal(err)
	}
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trust := authority.ExplicitTrust{Owner: "fixture-owner", Executor: "fixture-executor",
		OwnerPublicKey: public, Coordinators: []string{"before", "after"}}
	a, err := authority.OpenSigned(state, trust, true)
	if err != nil {
		t.Fatal(err)
	}
	grant := authority.Policy{Owner: trust.Owner, Executor: trust.Executor, Subject: "owner-file-profile",
		Version: 1, Rights: []string{"shell.exec", authority.OrderedFileReplaceRight}}
	raw, err := authority.PolicySigningBytes(grant)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ApplyPolicy(authority.SignedPolicy{Record: grant, Signature: ed25519.Sign(key, raw)}); err != nil {
		t.Fatal(err)
	}
	fence := func(coordinator string, epoch uint64) {
		t.Helper()
		f := authority.Fence{Owner: trust.Owner, Executor: trust.Executor, Coordinator: coordinator, Epoch: epoch}
		wire, err := authority.FenceSigningBytes(f)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.ApplyFence(authority.SignedFence{Record: f, Signature: ed25519.Sign(key, wire)}); err != nil {
			t.Fatal(err)
		}
	}
	fence("before", 1)
	expect := func(coordinator string, epoch uint64, right string) authority.Attempt {
		return authority.Attempt{Owner: trust.Owner, Executor: trust.Executor, Subject: grant.Subject,
			Coordinator: coordinator, Epoch: epoch, Right: right}
	}
	authorize := func(want authority.Attempt) func(authority.Attempt) error {
		return func(actual authority.Attempt) error {
			if actual != want {
				return authority.ErrDenied
			}
			return nil
		}
	}

	var writerRequests atomic.Int64
	writer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writerRequests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer writer.Close()
	allowed, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{Name: "fixture-executor", HubURL: writer.URL, IdentityDir: t.TempDir(),
		InspectRoots: []string{allowed}})
	defer s.Close()
	roots := []string{allowed}
	ctx := withFilesystemACL(context.Background(), &hub.FilesystemACL{Version: 1, ProfileID: grant.Subject,
		ProfileVersion: 1, Target: "file:fixture-executor", Tool: "file_transfer",
		RootsDigest: "fixture-roots-v1", ReadRoots: &roots, WriteRoots: &roots})
	file := filepath.Join(allowed, "ordered.txt")
	direct := filepath.Join(allowed, "direct.txt")
	for _, path := range []string{file, direct} {
		if err := os.WriteFile(path, []byte("before"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path, expected string) {
		t.Helper()
		value, err := os.ReadFile(path)
		if err != nil || string(value) != expected {
			t.Fatalf("read %q, wanted %q: %v", value, expected, err)
		}
	}
	stage := func(path, replacement string) map[string]any {
		t.Helper()
		data := []byte(replacement)
		begin := transferTestCall(t, s, ctx, map[string]any{"action": "upload_replace", "path": path,
			"size": len(data), "sha256": transferDigest(data), "expected_sha256": transferDigest([]byte("before"))})
		id := begin["transfer_id"].(string)
		transferTestCall(t, s, ctx, map[string]any{"action": "upload_chunk", "path": path, "transfer_id": id,
			"data_base64": base64.StdEncoding.EncodeToString(data), "sha256": transferDigest(data)})
		return map[string]any{"action": "upload_commit", "path": path, "transfer_id": id}
	}

	before := expect("before", 1, authority.OrderedFileReplaceRight)
	var ordered map[string]any
	if e := a.Admit(before.Coordinator, before, authorize(before), func(authority.Attempt) error { return nil }); e != nil {
		t.Fatal(e)
	}
	ordered = stage(file, "after")
	shellAdmission := expect("before", 1, "shell.exec")
	if e := a.Admit(shellAdmission.Coordinator, shellAdmission, authorize(shellAdmission), func(authority.Attempt) error { return nil }); e != nil {
		t.Fatal(e)
	}
	live, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	process := exec.CommandContext(live, "/bin/sh", "-c", `IFS= read -r line; [ "$line" = "finish" ] && printf %s done > "$1"`,
		"fixture", filepath.Join(allowed, "shell.txt"))
	stdin, err := process.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = process.Wait() }()
	fence("after", 2)
	if e := a.Admit(shellAdmission.Coordinator, shellAdmission, authorize(shellAdmission), func(authority.Attempt) error {
		t.Error("old coordinator reached new ordered admission")
		return nil
	}); !errors.Is(e, authority.ErrDenied) {
		t.Fatalf("stale ordered shell admission got %v", e)
	}
	if _, e := io.WriteString(stdin, "finish\n"); e != nil {
		t.Fatal(e)
	}
	stdin.Close()
	if e := process.Wait(); e != nil {
		t.Fatal(e)
	}
	read(filepath.Join(allowed, "shell.txt"), "done")
	commit := func(authority.Attempt) error {
		_, e := s.mcpFileTransfer(ctx, ordered)
		return e
	}
	if e := a.CommitOrderedFile(before.Coordinator, before, authorize(before), commit); !errors.Is(e, authority.ErrDenied) {
		t.Fatalf("stale transactional commit got %v", e)
	}
	read(file, "before")
	destination := expect("after", 2, authority.OrderedFileReplaceRight)
	if e := a.CommitOrderedFile(destination.Coordinator, destination, func(authority.Attempt) error {
		return authority.ErrDenied
	}, commit); !errors.Is(e, authority.ErrDenied) {
		t.Fatalf("existing local authorization was not preserved: %v", e)
	}
	read(file, "before")
	if e := a.CommitOrderedFile(destination.Coordinator, destination, authorize(destination), commit); e != nil {
		t.Fatal(e)
	}
	read(file, "after")

	directCommit := stage(direct, "direct without writer")
	blocked := withFilesystemACL(context.Background(), &hub.FilesystemACL{Version: 1, ProfileID: grant.Subject,
		ProfileVersion: 1, RootsDigest: "fixture-roots-v1", ReadRoots: &roots})
	if _, e := s.mcpFileTransfer(blocked, directCommit); e == nil {
		t.Fatal("addressed route weakened existing write rights")
	}
	transferTestCall(t, s, ctx, directCommit)
	read(direct, "direct without writer")
	if got := writerRequests.Load(); got != 0 {
		t.Fatalf("local addressed transfer consulted the unavailable writer %d times", got)
	}
}
