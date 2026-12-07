package server

import (
	"context"
	"testing"
	"time"
)

func TestSelfRepairReexecPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, goos, value string
		want              bool
	}{
		{"HAOS opt-in", "linux", "1", true},
		{"Linux truthy opt-in", "linux", " true ", true},
		{"systemd default", "linux", "", false},
		{"Linux explicit false", "linux", "0", false},
		{"Android standalone", "android", "", true},
		{"Windows helper", "windows", "1", false},
		{"macOS supervisor", "darwin", "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHELLMCP_SELF_REPAIR_REEXEC", tc.value)
			if got := shouldReexecAfterSelfRepair(tc.goos); got != tc.want {
				t.Fatalf("reexec=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestSelfRepairDrainWaitsForLeasedWorkAndResumes(t *testing.T) {
	s := New(Config{SpillDir: t.TempDir()})
	defer s.Close()
	if !s.beginQueuePoll() {
		t.Fatal("initial poll denied")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type result struct {
		resume func()
		err    error
	}
	done := make(chan result, 1)
	go func() {
		resume, err := s.drainForSelfRepair(ctx)
		done <- result{resume, err}
	}()
	for {
		s.callbackMu.Lock()
		draining := s.queueDraining
		s.callbackMu.Unlock()
		if draining {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("drain not established")
		case <-time.After(time.Millisecond):
		}
	}
	if s.beginQueuePoll() {
		s.endQueuePoll()
		t.Fatal("new poll admitted during drain")
	}
	if _, finish, ok := s.beginCallback("direct", false); ok {
		finish()
		t.Fatal("direct callback admitted during drain")
	}
	_, finish, ok := s.beginCallback("leased", true)
	if !ok {
		t.Fatal("already leased callback refused")
	}
	s.endQueuePoll()
	select {
	case <-done:
		finish()
		t.Fatal("drain returned with active callback")
	case <-time.After(100 * time.Millisecond):
	}
	finish()
	select {
	case got := <-done:
		if got.err != nil || got.resume == nil {
			t.Fatalf("drain failed: %v", got.err)
		}
		if s.beginQueuePoll() {
			s.endQueuePoll()
			t.Fatal("drain released before restart")
		}
		got.resume()
	case <-ctx.Done():
		t.Fatal("drain did not complete")
	}
	if !s.beginQueuePoll() {
		t.Fatal("poll admission not restored")
	}
	s.endQueuePoll()
}

func TestSelfRepairDrainTimeoutLeavesExistingWorkAndAdmission(t *testing.T) {
	s := New(Config{SpillDir: t.TempDir()})
	defer s.Close()
	_, finish, ok := s.beginCallback("active", false)
	if !ok {
		t.Fatal("callback denied")
	}
	defer finish()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	resume, err := s.drainForSelfRepair(ctx)
	if err == nil || resume != nil {
		t.Fatalf("expected drain timeout, got %v", err)
	}
	if s.ActiveCallbacks() != 1 {
		t.Fatal("existing callback lost")
	}
	if !s.beginQueuePoll() {
		t.Fatal("admission not restored")
	}
	s.endQueuePoll()
}
