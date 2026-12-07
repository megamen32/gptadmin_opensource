package server

import (
	"testing"
	"time"
)

func TestQueueStalled(t *testing.T) {
	now := time.Now()
	if queueStalled(now.Add(-time.Minute), now, false) {
		t.Fatal("recent poll is not a stall")
	}
	if !queueStalled(now.Add(-11*time.Minute), now, false) {
		t.Fatal("11 min without a poll is a stall")
	}
	if queueStalled(now.Add(-11*time.Minute), now, true) {
		t.Fatal("draining gets a longer allowance")
	}
}
