package quorum

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func orderedTestStore(t *testing.T, node string, now time.Time) *OrderedLwwStore {
	t.Helper()
	s, err := OpenOrderedLwwStore(filepath.Join(t.TempDir(), "store.json"), node)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	return s
}

func TestOrderedMigrationCannotResurrectRevokedEnrollment(t *testing.T) {
	ctx := context.Background()
	s := orderedTestStore(t, "a", time.UnixMilli(1000))
	old, err := s.Put(ctx, "enrollment", "peer", []byte(`{}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(ctx, "enrollment", "peer"); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceCurrent(old, []byte(`{"approved":true}`)); err == nil {
		t.Fatal("migration accepted obsolete enrollment")
	}
	if _, ok, err := s.Get(ctx, "enrollment", "peer"); ok || err != nil {
		t.Fatal("revoked enrollment became visible")
	}
}

func TestOrderedLWWConcurrentWritesHaveDeterministicWinner(t *testing.T) {
	ctx := context.Background()
	a := orderedTestStore(t, "a", time.UnixMilli(1000))
	b := orderedTestStore(t, "b", time.UnixMilli(1000))
	_, err := a.Put(ctx, "routes", "svc", []byte(`{"port":1}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.Put(ctx, "routes", "svc", []byte(`{"port":2}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := AntiEntropy(ctx, a, b); err != nil {
		t.Fatal(err)
	}
	left, _, _ := a.Get(ctx, "routes", "svc")
	right, _, _ := b.Get(ctx, "routes", "svc")
	if string(left.Value) != string(right.Value) || string(left.Value) != `{"port":2}` {
		t.Fatalf("stores diverged: left=%s right=%s", left.Value, right.Value)
	}
}

func TestOrderedLWWDeleteWinsWhenItHasNewerHLC(t *testing.T) {
	ctx := context.Background()
	a := orderedTestStore(t, "a", time.UnixMilli(2000))
	b := orderedTestStore(t, "b", time.UnixMilli(2001))
	write, err := a.Put(ctx, "auth", "policy", []byte(`{"allow":true}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	delete, err := b.Delete(ctx, "auth", "policy")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Merge(ctx, []ControlRecord{delete}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := a.Get(ctx, "auth", "policy"); err != nil || ok {
		t.Fatalf("delete did not win: record=%#v ok=%v err=%v", write, ok, err)
	}
}

func TestOrderedLWWMergeObservesClockSkewAndConverges(t *testing.T) {
	ctx := context.Background()
	a := orderedTestStore(t, "a", time.UnixMilli(3000))
	b := orderedTestStore(t, "b", time.UnixMilli(2990))
	ra, err := a.Put(ctx, "enrollment", "node-a", []byte(`{"enabled":true}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Merge(ctx, []ControlRecord{ra}); err != nil {
		t.Fatal(err)
	}
	rb, err := b.Put(ctx, "enrollment", "node-b", []byte(`{"enabled":true}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if rb.HLC.Compare(ra.HLC) <= 0 {
		t.Fatalf("HLC regressed after observing future clock: %#v <= %#v", rb.HLC, ra.HLC)
	}
	if err := AntiEntropy(ctx, a, b); err != nil {
		t.Fatal(err)
	}
	ad, _ := a.Digests(ctx)
	bd, _ := b.Digests(ctx)
	if len(ad) != len(bd) || len(ad) != 2 {
		t.Fatalf("partition heal did not converge: a=%#v b=%#v", ad, bd)
	}
}

func TestOrderedLWWIdempotencyTTL(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(4000)
	s := orderedTestStore(t, "a", now)
	if _, err := s.Put(ctx, "idempotency", "k", []byte(`{"status":"ok"}`), time.Second); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Get(ctx, "idempotency", "k"); !ok {
		t.Fatal("fresh idempotency key missing")
	}
	s.now = func() time.Time { return now.Add(2 * time.Second) }
	if _, ok, _ := s.Get(ctx, "idempotency", "k"); ok {
		t.Fatal("expired idempotency key remained visible")
	}
}

func TestOrderedLWWSeedIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s := orderedTestStore(t, "node-a", time.UnixMilli(5000))
	if err := s.Seed(ctx, "policy", "admin", []byte(`{"allow":true}`), 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Seed(ctx, "policy", "admin", []byte(`{"allow":false}`), 0); err != nil {
		t.Fatal(err)
	}
	r, ok, err := s.Get(ctx, "policy", "admin")
	if err != nil || !ok || string(r.Value) != `{"allow":true}` {
		t.Fatalf("repeated seed overwrote the snapshot: record=%s ok=%v err=%v", r.Value, ok, err)
	}
}
