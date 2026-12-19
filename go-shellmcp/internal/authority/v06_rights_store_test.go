package authority

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
)

const rightsChildEnv = "GPTADMIN_TEST_V06_RIGHTS_CHILD"

type rightsChildFixture struct {
	Dir    string
	Anchor originalenvelope.Anchor
	Update originalenvelope.SignedRights
}

func TestV06RightsStoreChild(t *testing.T) {
	value := os.Getenv(rightsChildEnv)
	if value == "" {
		t.Skip("isolated subprocess only")
	}
	var f rightsChildFixture
	if json.Unmarshal([]byte(value), &f) != nil {
		t.Fatal("invalid fixture")
	}
	s, err := OpenV06Rights(f.Dir, f.Anchor, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(f.Anchor.Executor, f.Update); err != nil {
		t.Fatal(err)
	}
}

func TestV06RightsReplaceRevokeAndPersistAcrossProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX private-file acceptance")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authorPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	siblingPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	anchor := originalenvelope.Anchor{Domain: "domain-a", Executor: "executor-a", Owner: originalenvelope.PublicKey(ownerPub)}
	subject := originalenvelope.PublicKey(authorPub)
	check := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	_, err = OpenV06Rights(dir, anchor, false)
	check(err, ErrDisabled)
	store, err := OpenV06Rights(dir, anchor, true)
	check(err, nil)
	r := originalenvelope.Rights{Domain: anchor.Domain, Executor: anchor.Executor, Subject: subject, Version: 1,
		Allow: []originalenvelope.Permission{{Tool: "file", Action: "read"}, {Tool: "file", Action: "inspect"}}, EffectClasses: []string{"idempotent"}}
	sign := func(r originalenvelope.Rights) originalenvelope.SignedRights {
		t.Helper()
		value, err := originalenvelope.RightsSigningBytes(r)
		check(err, nil)
		return originalenvelope.SignedRights{Record: r, Signature: ed25519.Sign(ownerPriv, value)}
	}
	old := sign(r)
	check(store.Apply(anchor.Executor, old), nil)
	r.Version++
	r.Allow = []originalenvelope.Permission{{Tool: "file", Action: "inspect"}}
	check(store.Apply(anchor.Executor, sign(r)), nil)
	statePath := filepath.Join(dir, v06RightsDirectory, stateName)
	info, err := os.Stat(statePath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("stored grants not private")
	}
	installed, err := store.Read(anchor.Executor, subject)
	check(err, nil)
	if installed.CurrentVersion != 2 || len(installed.Record.Allow) != 1 || installed.Record.Allow[0].Action != "inspect" {
		t.Fatal("addressed complete rights were not replaced")
	}
	// A caller cannot mutate its returned copy.
	installed.Record.Allow[0].Action = "bad"
	present, err := store.Read(anchor.Executor, subject)
	check(err, nil)
	if present.Record.Allow[0].Action != "inspect" {
		t.Fatal("read aliased installed rights")
	}
	before, err := os.ReadFile(statePath)
	check(err, nil)
	other := r
	other.Executor = "sibling-executor"
	other.Version++
	check(store.Apply(anchor.Executor, sign(other)), ErrDenied)
	check(store.Apply("sibling-executor", sign(r)), ErrDenied)
	_, err = store.Read("sibling-executor", subject)
	check(err, ErrDenied)
	_, err = store.Read(anchor.Executor, originalenvelope.PublicKey(siblingPub))
	check(err, ErrDenied)
	unsigned := r
	unsigned.Version++
	check(store.Apply(anchor.Executor, originalenvelope.SignedRights{Record: unsigned}), ErrDenied)
	if got, err := os.ReadFile(statePath); err != nil || !bytes.Equal(got, before) {
		t.Fatal("unrelated or unsigned input changed durable rights")
	}
	r.Version++
	r.Allow = nil
	revoked := sign(r)
	payload, err := json.Marshal(rightsChildFixture{dir, anchor, revoked})
	check(err, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV06RightsStoreChild$", "-test.count=1")
	command.Env = append(os.Environ(), rightsChildEnv+"="+string(payload))
	if err := command.Run(); err != nil {
		t.Fatal("independent local update did not persist")
	}
	store, err = OpenV06Rights(dir, anchor, true)
	check(err, nil)
	view, err := store.Read(anchor.Executor, subject)
	check(err, nil)
	if view.CurrentVersion != r.Version || len(view.Record.Allow) != 0 || view.Conflict {
		t.Fatal("independent process revoke was lost")
	}
	check(store.Apply(anchor.Executor, old), ErrStale)
	conflicting := r
	conflicting.Allow = []originalenvelope.Permission{{Tool: "file", Action: "read"}}
	check(store.Apply(anchor.Executor, sign(conflicting)), ErrConflict)
	store, err = OpenV06Rights(dir, anchor, true)
	check(err, nil)
	view, err = store.Read(anchor.Executor, subject)
	check(err, nil)
	if !view.Conflict || view.CurrentVersion != r.Version {
		t.Fatal("same version conflict did not survive restart")
	}
	check(store.Apply(anchor.Executor, revoked), ErrConflict)
	recovery := r
	recovery.Version++
	check(store.Apply(anchor.Executor, sign(recovery)), nil)
	view, err = store.Read(anchor.Executor, subject)
	check(err, nil)
	if view.Conflict || view.CurrentVersion != recovery.Version || len(view.Record.Allow) != 0 {
		t.Fatal("higher complete revoke failed to clear conflict")
	}
}

func TestV06RightsStoreRejectsUnsignedDiskStateWithoutRepair(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX private-file acceptance")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	author, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	anchor := originalenvelope.Anchor{Domain: "domain-a", Executor: "executor-a", Owner: originalenvelope.PublicKey(pub)}
	subject := originalenvelope.PublicKey(author)
	s, err := OpenV06Rights(dir, anchor, true)
	if err != nil {
		t.Fatal(err)
	}
	r := originalenvelope.Rights{Domain: anchor.Domain, Executor: anchor.Executor, Subject: subject, Version: 1,
		Allow: []originalenvelope.Permission{{Tool: "file", Action: "read"}}, EffectClasses: []string{"idempotent"}}
	canonical, err := originalenvelope.RightsSigningBytes(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(anchor.Executor, originalenvelope.SignedRights{Record: r, Signature: ed25519.Sign(private, canonical)}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, v06RightsDirectory, stateName)
	bytesOnDisk, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var state v06RightsDisk
	if json.Unmarshal(bytesOnDisk, &state) != nil {
		t.Fatal("unexpected state fixture")
	}
	entry := state.Rights[subjectIndex(subject)]
	entry.Record.Allow[0].Action = "other"
	state.Rights[subjectIndex(subject)] = entry
	tampered, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, tampered, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(anchor.Executor, subject); !errors.Is(err, ErrDenied) {
		t.Fatal("unsigned disk contents were trusted")
	}
	if _, err := OpenV06Rights(dir, anchor, true); !errors.Is(err, ErrDenied) {
		t.Fatal("unsigned disk contents were restored")
	}
	if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, tampered) {
		t.Fatal("unauthenticated disk contents triggered automatic repair or change")
	}
}
