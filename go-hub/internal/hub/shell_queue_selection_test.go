package hub

import (
	"errors"
	"reflect"
	"strconv"
	"testing"
)

// Fast unit, expected1s/max10s: bounded capability selection only. No runtime claim.
func TestQueueChoiceLegacyHeadAllowsCompatibleTail(t *testing.T) {
	q := []string{"large", "small", "later"}
	choice, err := chooseShellQueueEnvelope(q, 8, func(id string) ([]byte, bool, error) {
		if id == "large" {
			return make([]byte, 8), true, nil
		}
		return []byte("{}"), true, nil
	})
	if err != nil || choice.ID != "small" || !reflect.DeepEqual(choice.Queue, []string{"large", "later"}) {
		t.Fatalf("compatible tail blocked: %+v %v", choice, err)
	}
	if !reflect.DeepEqual(q, []string{"large", "small", "later"}) {
		t.Fatal("original backing array mutated")
	}
	// Same original large ID becomes eligible after the reader update.
	updated, err := chooseShellQueueEnvelope(choice.Queue, 64, func(string) ([]byte, bool, error) { return make([]byte, 8), true, nil })
	if err != nil || updated.ID != "large" {
		t.Fatal("original incompatible job lost")
	}
}

func TestQueueChoiceUnknownEncodingFailsWithoutSelectingTail(t *testing.T) {
	calls := 0
	failure := errors.New("invalid envelope")
	choice, err := chooseShellQueueEnvelope([]string{"bad", "small"}, 8, func(string) ([]byte, bool, error) { calls++; return nil, true, failure })
	if err != failure || choice.ID != "" || calls != 1 {
		t.Fatal("unknown envelope bypassed")
	}
}

func TestQueueChoiceBoundsInspectionAndPreservesBlockedOrder(t *testing.T) {
	q := make([]string, 17)
	for i := range q {
		q[i] = string(rune('a' + i))
	}
	calls := 0
	choice, err := chooseShellQueueEnvelope(q, 8, func(string) ([]byte, bool, error) { calls++; return make([]byte, 8), true, nil })
	if err != nil || calls != 16 || !choice.WindowExhausted || !choice.Oversized || !reflect.DeepEqual(choice.Queue, q) {
		t.Fatalf("unbounded or reordered inspection: %+v calls=%d", choice, calls)
	}
}

func TestQueueChoicePrunesOnlyKnownTerminalWithinWindow(t *testing.T) {
	q := make([]string, 17)
	for i := range q {
		q[i] = "terminal"
	}
	choice, err := chooseShellQueueEnvelope(q, 8, func(string) ([]byte, bool, error) { return nil, false, nil })
	if err != nil || choice.ID != "" || !choice.WindowExhausted || !reflect.DeepEqual(choice.Queue, []string{"terminal"}) {
		t.Fatal("terminal window made no progress or dropped unknown tail")
	}
}

func TestOlderWorkerCannotBlockOrdinaryJobBehindSecretWindow(t *testing.T) {
	var jobs []string
	for i := 0; i < 32; i++ {
		jobs = append(jobs, "secret-"+strconv.Itoa(i))
	}
	jobs = append(jobs, "ordinary")
	poll := func(queue []string) shellQueueChoice {
		t.Helper()
		c, err := chooseShellQueueEnvelope(queue, 1024, func(id string) ([]byte, bool, error) {
			if id == "ordinary" {
				return []byte("{}"), true, nil
			}
			return nil, true, errReceiptRedactionCapability
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	q := jobs
	for i := 0; i < 2; i++ {
		c := poll(q)
		if c.ID != "" || !c.NeedsReceiptRedaction || !c.WindowExhausted || len(c.Queue) != len(jobs) {
			t.Fatal("incompatible jobs were dropped or prematurely dispatched")
		}
		q = c.Queue
	}
	c := poll(q)
	if c.ID != "ordinary" || len(c.Queue) != 32 {
		t.Fatal("older worker did not run eligible job")
	}
	if !reflect.DeepEqual(c.Queue, jobs[:32]) {
		t.Fatal("protected jobs lost or duplicated")
	}
}

func TestQueueChoiceIdentityConflictDoesNotBlockCompatibleWork(t *testing.T) {
	var queue []string
	for i := 0; i < 17; i++ {
		queue = append(queue, "pinned-"+strconv.Itoa(i))
	}
	queue = append(queue, "ordinary")
	inspect := func(id string) ([]byte, bool, error) {
		if id == "ordinary" {
			return []byte("{}"), true, nil
		}
		return nil, true, errShellQueueMachineChanged
	}
	first, err := chooseShellQueueEnvelope(queue, 1024, inspect)
	if err != nil || first.ID != "" || !first.WindowExhausted || first.NeedsReceiptRedaction || len(first.Queue) != len(queue) {
		t.Fatalf("invalid deferral: %+v %v", first, err)
	}
	second, err := chooseShellQueueEnvelope(first.Queue, 1024, inspect)
	if err != nil || second.ID != "ordinary" || len(second.Queue) != 17 || second.NeedsReceiptRedaction {
		t.Fatalf("compatible work blocked: %+v %v", second, err)
	}
	seen := map[string]bool{}
	for _, id := range second.Queue {
		seen[id] = true
	}
	for _, id := range queue[:17] {
		if !seen[id] {
			t.Fatalf("lost original pinned job %q", id)
		}
	}
}
