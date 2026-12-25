package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
)

// exchangeNode is a Hub whose peers are reached through direct calls, so a test
// sees every message the record exchange sends.
type exchangeNode struct {
	*Server
	store *quorum.OrderedLwwStore
}

func newExchangeNode(t *testing.T, id string) exchangeNode {
	t.Helper()
	store, err := quorum.OpenOrderedLwwStore(filepath.Join(t.TempDir(), "ordered-control.json"), id)
	if err != nil {
		t.Fatal(err)
	}
	return exchangeNode{&Server{cfg: FromEnv(), ordered: &orderedControl{OrderedLwwStore: store, id: id}}, store}
}

func (n exchangeNode) put(t *testing.T, namespace, key, value string) {
	t.Helper()
	if err := n.store.ApplyBatch(context.Background(), []quorum.Mutation{{Namespace: namespace, Key: key, Record: quorum.Record{Value: orderedJSON(value)}}}); err != nil {
		t.Fatal(err)
	}
}

func (n exchangeNode) has(namespace, key string) bool {
	for _, r := range n.store.Records(namespace) {
		if r.Key == key {
			return true
		}
	}
	return false
}

type exchangeTraffic struct {
	mu           sync.Mutex
	notes, lists int
	largest      int
	replies      []orderedExchange
}

func (c *exchangeTraffic) counts() (notes, lists int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.notes, c.lists
}

// link delivers a request to a node the way its control service would. A
// listOnly node behaves like a release without the fingerprint exchange: it
// shares every record and gives no answer to a note.
func (n exchangeNode) link(from string, traffic *exchangeTraffic, listOnly bool) orderedSend {
	return func(ctx context.Context, _ string, body any) ([]byte, error) {
		raw := orderedJSON(body)
		if note, ok := decodeOrderedNote(raw); ok {
			traffic.mu.Lock()
			traffic.notes++
			traffic.mu.Unlock()
			if listOnly {
				return nil, errors.New("empty service reply")
			}
			return orderedJSON(n.answerOrderedNote(from, note)), nil
		}
		var have []quorum.Digest
		if err := json.Unmarshal(raw, &have); err != nil {
			return nil, err
		}
		reply, err := n.newerOrderedRecords(ctx, have)
		if err != nil {
			return nil, err
		}
		if listOnly {
			known := map[string]bool{}
			for _, d := range have {
				known[d.Namespace+"/"+d.Key] = true
			}
			for _, r := range n.store.Records("idempotency") {
				if !known["idempotency/"+r.Key] {
					reply.Records = append(reply.Records, r)
				}
			}
		}
		traffic.mu.Lock()
		defer traffic.mu.Unlock()
		traffic.lists++
		traffic.replies = append(traffic.replies, reply)
		traffic.largest = max(traffic.largest, len(orderedJSON(reply)))
		return orderedJSON(reply), nil
	}
}

func (n exchangeNode) follow(t *testing.T, peers map[string]orderedSend) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go n.followOrderedRecords(ctx, func(context.Context) map[string]orderedSend { return peers })
}

func TestOrderedExchangeSpeaksOnlyWhenRecordsChange(t *testing.T) {
	a, b, c := newExchangeNode(t, "a"), newExchangeNode(t, "b"), newExchangeNode(t, "c")
	var traffic exchangeTraffic
	a.follow(t, map[string]orderedSend{"b": b.link("a", &traffic, false), "c": c.link("a", &traffic, false)})
	b.follow(t, map[string]orderedSend{"a": a.link("b", &traffic, false), "c": c.link("b", &traffic, false)})
	c.follow(t, map[string]orderedSend{"a": a.link("c", &traffic, false), "b": b.link("c", &traffic, false)})
	a.put(t, "policy", "first", "one")
	waitForOrdered(t, func() bool { return b.has("policy", "first") && c.has("policy", "first") })
	settled := func() bool {
		before, lists := traffic.counts()
		time.Sleep(2*orderedSyncRetry + 100*time.Millisecond)
		notes, after := traffic.counts()
		return notes == before && after == lists
	}
	deadline := time.Now().Add(15 * time.Second)
	for !settled() {
		if time.Now().After(deadline) {
			notes, lists := traffic.counts()
			t.Fatalf("equal replicas keep talking: %d notes, %d record lists", notes, lists)
		}
	}

	started := time.Now()
	b.put(t, "policy", "second", "two")
	waitForOrdered(t, func() bool { return a.has("policy", "second") && c.has("policy", "second") })
	if took := time.Since(started); took > time.Second {
		t.Fatalf("a change waited %v for the next round", took)
	}
}

func TestOrderedExchangeConvergesWithOlderRelease(t *testing.T) {
	updated, older := newExchangeNode(t, "updated"), newExchangeNode(t, "older")
	older.put(t, "policy", "kept", "one")
	older.put(t, "idempotency", "retry-key", "owned by the older hub")
	var traffic exchangeTraffic
	send := older.link("updated", &traffic, true)
	for range 3 {
		if err := updated.exchangeOrdered(context.Background(), "older", send); err != nil {
			t.Fatal(err)
		}
	}
	if !updated.has("policy", "kept") {
		t.Fatal("the older peer's record did not arrive")
	}
	if updated.has("idempotency", "retry-key") {
		t.Fatal("a retry key was copied from another Hub")
	}
	if notes, _ := traffic.counts(); notes != 1 {
		t.Fatalf("asked an older peer for its fingerprint %d times in a row", notes)
	}
	for i, reply := range traffic.replies[1:] {
		if len(reply.Records) != 0 {
			t.Fatalf("list %d received records again: %+v", i+2, reply.Records)
		}
	}
	// The older peer reads this Hub's list and must not see its retry keys.
	updated.put(t, "idempotency", "local-key", "owned here")
	reply, err := updated.newerOrderedRecords(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reply.Records {
		if r.Namespace == "idempotency" {
			t.Fatalf("offered a retry key: %s", r.Key)
		}
	}
}

// MeshD refuses a control reply over 128 KiB, so a new member must be able to
// read a larger store in parts.
func TestOrderedExchangeReadsLargeStoreInParts(t *testing.T) {
	full, fresh := newExchangeNode(t, "full"), newExchangeNode(t, "fresh")
	for i := range 40 {
		full.put(t, "policy", fmt.Sprintf("profile-%02d", i), strings.Repeat("x", 8<<10))
	}
	var traffic exchangeTraffic
	if err := fresh.exchangeOrdered(context.Background(), "full", full.link("fresh", &traffic, false)); err != nil {
		t.Fatal(err)
	}
	if fresh.store.Fingerprint() != full.store.Fingerprint() {
		t.Fatalf("read %d of 40 records", len(fresh.store.Records("policy")))
	}
	if traffic.largest > 128<<10 {
		t.Fatalf("a reply took %d bytes", traffic.largest)
	}
}

// Records of a former member are refused here. They must not hold back the
// records that come after them.
func TestOrderedExchangePassesRefusedRecords(t *testing.T) {
	gone, full, fresh := newExchangeNode(t, "gone"), newExchangeNode(t, "full"), newExchangeNode(t, "fresh")
	for i := range 40 {
		gone.put(t, "expose_route", fmt.Sprintf("old-%02d", i), strings.Repeat("x", 8<<10))
	}
	if err := full.store.Merge(context.Background(), gone.store.Records("expose_route")); err != nil {
		t.Fatal(err)
	}
	full.put(t, "policy", "current", "one")
	members := quorum.RosterState{Members: map[string]bool{"full": true, "fresh": true}}
	fresh.store.BindRoster(func() quorum.RosterState { return members })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var traffic exchangeTraffic
	send := full.link("fresh", &traffic, false)
	bounded := func(ctx context.Context, peer string, body any) ([]byte, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return send(ctx, peer, body)
	}
	if err := fresh.exchangeOrdered(ctx, "full", bounded); err != nil {
		t.Fatal(err)
	}
	if !fresh.has("policy", "current") || fresh.has("expose_route", "old-00") {
		t.Fatalf("policy arrived=%t, refused record stored=%t", fresh.has("policy", "current"), fresh.has("expose_route", "old-00"))
	}
}

// The status file is written for other processes. While the disk holds that
// write back, this Hub must keep trusting the view it has just observed.
func TestOrderedAdmissionSurvivesBlockedStatusFile(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"a": ingressReader, "b": ingressWriter}}
	s := ingressServer(t, mesh, "c", 7)
	directory := filepath.Join(t.TempDir(), "absent")
	s.ordered.statusFile = filepath.Join(directory, "owner-status.json")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.mirrorOrderedStatus(ctx, 5*time.Millisecond, 30*time.Millisecond)
	waitForOrdered(t, func() bool {
		writer, reason := s.ordered.liveWriterCause(ctx)
		return writer == "b" && reason == ""
	})
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("the status file was written after all: %v", err)
	}
}
