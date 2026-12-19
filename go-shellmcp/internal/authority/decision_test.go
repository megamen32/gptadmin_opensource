package authority

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestVerifiedPolicyVersionIsOrderIndependentAndComplete(t *testing.T) {
	old := durablePolicy{Version: 3, Rights: []string{"read", "write"}}
	_, changed, err := policyDecision(old, Policy{Version: 3, Rights: []string{"write", "read"}})
	if changed || err != nil {
		t.Fatalf("reorder was not a replay: %v", err)
	}
	_, changed, err = policyDecision(old, Policy{Version: 4, Rights: []string{"read", "read"}})
	if changed || !errors.Is(err, ErrDenied) {
		t.Fatalf("duplicate unexpectedly replaced grant: %v", err)
	}
	next, changed, err := policyDecision(old, Policy{Version: 4})
	if !changed || err != nil || next.Version != 4 || len(next.Rights) != 0 {
		t.Fatal("complete empty record did not revoke")
	}
}

func TestInterruptedCommitDoesNotRestoreOrReinitializeRights(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pins := Pins{Owner: "owner", Executor: "node-a", Coordinators: []string{"coordinator-a"}}
	s, err := openLocal(dir, pins, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.applyPolicy("owner", Policy{Owner: "owner", Executor: "node-a", Subject: "client-a", Version: 1, Rights: []string{"read"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.applyFence("owner", Fence{Owner: "owner", Executor: "node-a", Coordinator: "coordinator-a", Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.setGuard(dirtyGuard, false); err != nil {
		t.Fatal(err)
	}
	a := Attempt{Owner: "owner", Executor: "node-a", Subject: "client-a", Coordinator: "coordinator-a", Epoch: 1, Right: "read"}
	if err := s.admit("coordinator-a", a, func() error { t.Fatal("uncertain state reserved a command"); return nil }); !errors.Is(err, ErrDenied) {
		t.Fatalf("interrupted commit not denied: %v", err)
	}
	if _, err := openLocal(dir, pins, true); !errors.Is(err, ErrDenied) {
		t.Fatalf("reopen accepted unknown state: %v", err)
	}
	if err := os.Remove(filepath.Join(s.dir, stateName)); err != nil {
		t.Fatal(err)
	}
	if _, err := openLocal(dir, pins, true); err == nil {
		t.Fatal("existing authority directory silently initialized without history")
	}
}

func TestAdmissionReservationAndRevocationAreOrderedAcrossStoreHandles(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pins := Pins{Owner: "owner", Executor: "node-a", Coordinators: []string{"coordinator-a"}}
	a, err := openLocal(dir, pins, true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := openLocal(dir, pins, true)
	if err != nil {
		t.Fatal(err)
	}
	p := Policy{Owner: "owner", Executor: "node-a", Subject: "client", Version: 1, Rights: []string{"read"}}
	if err := a.applyPolicy("owner", p); err != nil {
		t.Fatal(err)
	}
	if err := a.applyFence("owner", Fence{Owner: "owner", Executor: "node-a", Coordinator: "coordinator-a", Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	ready, release := make(chan struct{}), make(chan struct{})
	admitted, revoked := make(chan error, 1), make(chan error, 1)
	request := Attempt{Owner: "owner", Executor: "node-a", Subject: "client", Coordinator: "coordinator-a", Epoch: 1, Right: "read"}
	var reservations atomic.Int32
	go func() {
		admitted <- a.admit("coordinator-a", request, func() error { close(ready); <-release; reservations.Add(1); return nil })
	}()
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("reservation did not start")
	}
	go func() { clear := p; clear.Version++; clear.Rights = nil; revoked <- b.applyPolicy("owner", clear) }()
	select {
	case err := <-revoked:
		close(release)
		t.Fatalf("revocation bypassed reservation lock: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-admitted; err != nil {
		t.Fatal(err)
	}
	if err := <-revoked; err != nil {
		t.Fatal(err)
	}
	if err := a.admit("coordinator-a", request, func() error { reservations.Add(1); return nil }); !errors.Is(err, ErrDenied) || reservations.Load() != 1 {
		t.Fatalf("revocation did not fence future admission: %v reservations=%d", err, reservations.Load())
	}
}
