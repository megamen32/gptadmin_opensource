package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func TestSequencedOperationDoesNotResurrectAfterRetirementAndRestart(t *testing.T) {
	dir := t.TempDir()
	replies := make(chan hub.TaskResult, 20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got hub.TaskResult
		if err := json.NewDecoder(r.Body).Decode(&got); err == nil && got.ID != "" {
			replies <- got
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()
	cfg := Config{HubURL: server.URL, OperationSequenceV1: true, Name: "test", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), ReplayWindow: time.Minute}
	stream := strings.Repeat("a", 64)
	op := func(seq uint64, request byte) string {
		return fmt.Sprintf("seq1.%s.%d.%s", stream, seq, strings.Repeat(string(request), 64))
	}
	n := 0
	run := func(s *Server, operation, job string) {
		t.Helper()
		s.performOperation(operation, hub.TaskResult{ID: job}, "full payload", func() hub.TaskResult {
			n++
			return hub.TaskResult{ID: job, Result: "one effect"}
		})
	}
	s := New(cfg)
	run(s, op(2, 'b'), "operation-first")
	if n != 1 {
		t.Fatalf("new sequence envelope must execute once before retirement, effects=%d", n)
	}
	if err := s.ackOperation(hub.TaskResult{ID: "operation-first", OperationID: op(2, 'b')}); err != nil {
		t.Fatal(err)
	}
	// The stream has its own shard, indexed by the first byte of its binding.
	if err := s.pruneSequencedOperations(0xaa, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = New(cfg)
	defer s.Close()
	run(s, op(2, 'b'), "retired-repeat")
	if n != 1 {
		t.Fatalf("known retired sequence executed again, effects=%d", n)
	}
	found := false
	for len(replies) > 0 {
		reply := <-replies
		if reply.ID == "retired-repeat" {
			code, _ := reply.Error.(map[string]any)
			found = code["code"] == "TOO_OLD"
		}
	}
	if !found {
		t.Fatal("executor did not report TOO_OLD for retired retry")
	}
	run(s, op(1, 'c'), "unseen-earlier")
	if n != 2 {
		t.Fatalf("unseen earlier sequence was rejected, effects=%d", n)
	}
	run(s, op(1, 'd'), "conflicting-request")
	if n != 2 {
		t.Fatal("changing the request ID for a live sequence ran a second operation")
	}

}

func TestSequencedOperationFailsClosedOnUnavailableJournal(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "shellmcp-operations", "sequence-v1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	shardFile := filepath.Join(root, "aa")
	if err := os.Mkdir(shardFile, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{OperationSequenceV1: true, IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")}
	s := New(cfg)
	defer s.Close()
	envelope := "seq1." + strings.Repeat("a", 64) + ".1." + strings.Repeat("b", 64)
	var effects atomic.Int64
	s.performOperation(envelope, hub.TaskResult{ID: "unavailable"}, "payload", func() hub.TaskResult {
		effects.Add(1)
		return hub.TaskResult{ID: "unavailable"}
	})
	if effects.Load() != 0 {
		t.Fatal("failed storage permitted an execution")
	}
}

func TestSequencedOperationWillNotEvictAReceiptWhenRetirementIsFull(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{OperationSequenceV1: true, IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")}
	s := New(cfg)
	defer s.Close()
	stream := strings.Repeat("a", 64)
	operation := "seq1." + stream + ".255." + strings.Repeat("b", 64)
	var retained operationRetirement
	for i := 1; i <= maxOperationRetirementRanges; i++ {
		retained.Sparse = append(retained.Sparse, operationSequenceRange{First: uint64(i * 2), Last: uint64(i * 2)})
	}
	location := operationLocation{index: 0xaa, sequenced: true}
	if err := s.operationLocationShard(location, true, func(_ string, b *operationShard) (bool, error) {
		b.Retired = map[string]operationRetirement{stream: retained}
		b.Slots[0] = operationRecord{Key: operation, Job: "kept", Digest: strings.Repeat("c", 64), Expires: time.Now().Add(-time.Hour).UnixNano(), Delivered: true}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.pruneSequencedOperations(0xaa, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		if b.Slots[0].Key != operation || b.Retired[stream].tooOld(255) {
			t.Fatalf("capacity retired or erased the stored receipt: %#v", b.Slots[0])
		}
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
}
