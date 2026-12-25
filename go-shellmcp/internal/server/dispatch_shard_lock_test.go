package server

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

// One command holds its shard while the disk writes it. Commands of other
// shards must not queue behind that write.
func TestDispatchShardsDoNotWaitForEachOther(t *testing.T) {
	s := New(Config{IdentityDir: t.TempDir()})
	defer s.Close()
	entered, release, first := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		first <- s.withDispatchBucket(1, true, func(*dispatchBucket) (bool, error) {
			close(entered)
			<-release
			return false, nil
		})
	}()
	<-entered
	started := time.Now()
	err := s.withDispatchBucket(2, true, func(*dispatchBucket) (bool, error) { return false, nil })
	if took := time.Since(started); err != nil || took > time.Second {
		t.Errorf("another shard waited %s: %v", took, err)
	}
	if err := s.withDispatchBucket(1, true, func(*dispatchBucket) (bool, error) { return false, nil }); err == nil {
		t.Error("the same shard was changed by two commands at once")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}

// The previous version takes claims.lock alone for every shard. During an
// update both versions can run, and it must keep them apart.
func TestDispatchKeepsOutPreviousVersion(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{IdentityDir: dir})
	defer s.Close()
	entered, release, first := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		first <- s.withDispatchBucket(1, true, func(*dispatchBucket) (bool, error) {
			close(entered)
			<-release
			return false, nil
		})
	}()
	<-entered
	previous := flock.New(filepath.Join(dir, "shellmcp-dispatch", "claims.lock"))
	defer previous.Close()
	if held, err := previous.TryLock(); err != nil || held {
		t.Errorf("the previous version entered beside a claim: held=%v err=%v", held, err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if held, err := previous.TryLock(); err != nil || !held {
		t.Fatalf("the journal stayed locked: held=%v err=%v", held, err)
	}
	if err := s.withDispatchBucket(2, true, func(*dispatchBucket) (bool, error) { return false, nil }); err == nil {
		t.Error("a claim was changed while the previous version held the journal")
	}
}
