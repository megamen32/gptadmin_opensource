//go:build linux

package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	oe "github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
)

func TestV06OfflineRightsLifecycle(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	bin := filepath.Join(root, "shellmcp-go")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	dir := filepath.Join(root, "executor")
	id, err := security.LoadIdentity(dir, "offline")
	check(err)
	owner, key, err := ed25519.GenerateKey(nil)
	check(err)
	pub, author, err := ed25519.GenerateKey(nil)
	check(err)
	seed := filepath.Join(root, "owner")
	check(os.WriteFile(seed, key.Seed(), 0600))
	a := oe.Anchor{Domain: "offline", Executor: id.ServerID, Owner: oe.PublicKey(owner)}
	subject := oe.PublicKey(pub)
	b64 := base64.RawURLEncoding.EncodeToString
	sign := func(command, version string, options ...string) string {
		t.Helper()
		args := []string{command, "--owner-seed-file", seed, "--domain", a.Domain, "--executor", a.Executor, "--subject", b64(pub), "--version", version}
		out, err := exec.Command(bin, append(args, options...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", command, err, out)
		}
		path := filepath.Join(root, version+".json")
		check(os.WriteFile(path, out, 0600))
		return path
	}
	install := func(path string) *exec.Cmd {
		return exec.Command(bin, "install-v06-rights", "--identity-dir", dir, "--domain", a.Domain, "--owner-public-key", b64(owner), "--signed-rights", path)
	}
	first := sign("issue-v06-rights", "1", "--allow", "file/read", "--effect-class", "idempotent")
	if out, err := install(first).CombinedOutput(); err != nil {
		t.Fatalf("install: %v: %s", err, out)
	}
	store, err := authority.OpenV06Rights(dir, a, true)
	check(err)
	remote := a
	remote.Executor = "publisher"
	publisher, err := authority.OpenV06Rights(root, remote, true)
	check(err)
	query, err := store.SyncQuery()
	check(err)
	update := sign("issue-v06-rights", "2", "--previous", first, "--allow", "shell_exec/"+oe.NativeArgvPermission, "--effect-class", "unknown")
	raw, err := os.ReadFile(update)
	check(err)
	late, err := publisher.SyncPage(a.Executor, query, []json.RawMessage{raw})
	check(err)
	if len(late.Records) != 1 {
		t.Fatal("expected a pending update for the offline executor")
	}
	carry, err := oe.NewNativeRightsCarry(a, subject, raw)
	check(err)
	wire, err := oe.SignNativeWithRights(author, a.Domain, a.Executor, subject, []string{"true"}, [16]byte{1}, 1, carry)
	check(err)
	cmd, err := oe.DecodeNative(wire)
	check(err)
	claim := func(allowed bool) {
		t.Helper()
		called := false
		err := store.WithNativeClaim(a.Executor, time.Now, cmd, func(oe.Verified) error { called = true; return nil })
		if called != allowed || (allowed && err != nil) || (!allowed && !errors.Is(err, authority.ErrDenied)) {
			t.Fatalf("allow=%t: called=%t err=%v", allowed, called, err)
		}
	}
	claim(false)
	if out, err := install(update).CombinedOutput(); err != nil {
		t.Fatalf("update: %v: %s", err, out)
	}
	claim(true)
	// The owner can revoke without another command from the author.
	revoke := sign("revoke-v06-rights", "3", "--previous", update)
	raw, err = os.ReadFile(revoke)
	check(err)
	current, err := store.SyncQuery()
	check(err)
	page, err := publisher.SyncPage(a.Executor, current, []json.RawMessage{raw})
	check(err)
	_, err = store.ApplySyncPage(current, page)
	check(err)
	claim(false)
	_, err = store.ApplySyncPage(query, late)
	check(err)
	if out, err := install(update).CombinedOutput(); err == nil || !bytes.Contains(out, []byte(authority.ErrStale.Error())) {
		t.Fatalf("stale install: %v: %s", err, out)
	}
	store, err = authority.OpenV06Rights(dir, a, true)
	check(err)
	view, err := store.Read(a.Executor, subject)
	check(err)
	if view.CurrentVersion != 3 || view.Conflict || len(view.Record.Allow) != 0 {
		t.Fatal("revocation did not survive late delivery and reopen")
	}
	claim(false)
}
