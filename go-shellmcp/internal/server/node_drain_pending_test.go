package server

import "testing"

func TestDrainPollForPendingWorkKeepsDirectCallbacksClosed(t *testing.T) {
	s := New(Config{SpillDir: t.TempDir()})
	defer s.Close()
	s.SetQueueDraining(true)
	s.SetQueueDrainPending(true)
	if _, _, ok := s.beginCallback("direct", false); ok {
		t.Fatal("direct callback admitted")
	}
	if !s.beginQueuePoll() {
		t.Fatal("existing queued work cannot be polled")
	}
	s.SetQueueDrainPending(false)
	if s.beginQueuePoll() {
		t.Fatal("new poll admitted after queue emptied")
	}
	if s.ActiveCallbacks() != 1 {
		t.Fatal("admitted poll disappeared during fence")
	}
	s.endQueuePoll()
	if s.ActiveCallbacks() != 0 {
		t.Fatal("completed poll remains counted")
	}
}

func TestDrainDoesNotWaitForSeparateCommands(t *testing.T) {
	s := New(Config{SpillDir: t.TempDir()})
	defer s.Close()
	_, finish, ok := s.beginCallback("separate", false)
	if !ok {
		t.Fatal("callback refused")
	}
	if s.followDetachedCallback("unknown")(); s.ActiveCallbacks() != 1 || len(s.DetachedCommands()) != 0 {
		t.Fatal("a callback stopped counting before its command had a worker")
	}
	delivered := s.followDetachedCallback("separate")
	s.detachedPending.Store("earlier", true)
	if found := s.DetachedCommands(); s.ActiveCallbacks() != 0 || !found["separate"] || !found["earlier"] || len(found) != 2 {
		t.Fatalf("separate commands still hold the stop: %d %v", s.ActiveCallbacks(), found)
	}
	// The answer is here: its delivery counts again.
	if delivered(); s.ActiveCallbacks() != 1 || s.DetachedCommands()["separate"] {
		t.Fatal("delivery of the answer is not counted")
	}
	if finish(); s.ActiveCallbacks() != 0 {
		t.Fatal("finished callback remains counted")
	}
}
