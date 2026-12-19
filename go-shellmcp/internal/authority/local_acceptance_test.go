package authority

import (
	"errors"
	"os"
	"testing"
)

func TestVerifiedPolicyAndFenceAdmissionAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pins := Pins{Owner: "owner", Executor: "node-a", Coordinators: []string{"coordinator-a", "coordinator-b"}}
	if _, err := openLocal(dir, pins, false); !errors.Is(err, ErrDisabled) {
		t.Fatal("foundation enabled without opt-in")
	}
	store, err := openLocal(dir, pins, true)
	if err != nil {
		t.Fatal(err)
	}
	policy := Policy{Owner: "owner", Executor: "node-a", Subject: "client-a", Version: 1, Rights: []string{"shell.read", "shell.write"}}
	fence := Fence{Owner: "owner", Executor: "node-a", Coordinator: "coordinator-a", Epoch: 1}
	a := Attempt{Owner: "owner", Executor: "node-a", Subject: "client-a", Coordinator: "coordinator-a", Epoch: 1, Right: "shell.write"}
	reservations := 0
	launch := func() error { reservations++; return nil }
	require := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	require(store.admit("coordinator-a", a, launch), ErrDenied)
	require(store.applyPolicy("someone-else", policy), ErrDenied)
	require(store.applyPolicy("owner", policy), nil)
	require(store.applyFence("owner", fence), nil)
	require(store.admit("coordinator-a", a, launch), nil)
	if reservations != 1 {
		t.Fatalf("expected one initial reservation, got %d", reservations)
	}
	a.Subject = "client-b"
	require(store.admit("coordinator-a", a, launch), ErrDenied)
	a.Subject = "client-a"
	a.Executor = "node-b"
	require(store.admit("coordinator-a", a, launch), ErrDenied)
	a.Executor = "node-a"
	require(store.admit("coordinator-b", a, launch), ErrDenied)
	conflict := policy
	conflict.Rights = []string{"shell.write"}
	require(store.applyPolicy("owner", conflict), ErrConflict)
	require(store.admit("coordinator-a", a, launch), ErrDenied)
	require(store.applyPolicy("owner", policy), ErrConflict)
	policy.Version = 2
	policy.Rights = nil
	require(store.applyPolicy("owner", policy), nil)
	store, err = openLocal(dir, pins, true)
	if err != nil {
		t.Fatal(err)
	}
	require(store.applyPolicy("owner", conflict), ErrStale)
	require(store.admit("coordinator-a", a, launch), ErrDenied)
	policy.Version = 3
	policy.Rights = []string{"shell.write"}
	require(store.applyPolicy("owner", policy), nil)
	fence.Epoch, fence.Coordinator = 2, "coordinator-b"
	require(store.applyFence("owner", fence), nil)
	require(store.admit("coordinator-a", a, launch), ErrDenied)
	a.Epoch, a.Coordinator = 2, "coordinator-b"
	require(store.admit("coordinator-b", a, launch), nil)
	if reservations != 2 {
		t.Fatalf("fence changed prior reservations or let a stale request through: %d", reservations)
	}
	conflictingFence := fence
	conflictingFence.Coordinator = "coordinator-a"
	require(store.applyFence("owner", conflictingFence), ErrConflict)
	require(store.admit("coordinator-b", a, launch), ErrDenied)
	fence.Epoch = 3
	require(store.applyFence("owner", fence), nil)
	a.Epoch = 3
	require(store.admit("coordinator-b", a, launch), nil)
	if reservations != 3 {
		t.Fatal("wrong number of future admissions")
	}
}
