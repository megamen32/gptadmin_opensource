package server

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
)

func TestOperationRetirementKeepsOutOfOrderGapsAndSurvivesRestore(t *testing.T) {
	state := operationRetirement{}
	step := func(seq uint64) {
		t.Helper()
		var accepted bool
		state, accepted = state.retire(seq, 3)
		if !accepted {
			t.Fatalf("could not retire known completed sequence %d", seq)
		}
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		state = operationRetirement{}
		if err := json.Unmarshal(raw, &state); err != nil {
			t.Fatal(err)
		}
	}
	step(3)
	step(5)
	if !state.tooOld(3) || !state.tooOld(5) || state.tooOld(1) || state.tooOld(4) {
		t.Fatalf("restored journal lost known operations or falsely retired a gap: %#v", state)
	}
	step(4)
	step(2)
	if state.Through != 0 || !reflect.DeepEqual(state.Sparse, []operationSequenceRange{{2, 5}}) {
		t.Fatalf("retirement ranges must coalesce across out-of-order arrival: %#v", state)
	}
	step(1)
	if state.Through != 5 || len(state.Sparse) != 0 || !state.tooOld(1) || state.tooOld(6) {
		t.Fatalf("contiguous retirements must compact into a monotonic floor: %#v", state)
	}
}

func TestOperationRetirementCapacityNeverForgetsKnownSequences(t *testing.T) {
	base := operationRetirement{}
	base, _ = base.retire(3, 1)
	if after, evicted := base.retire(9, 1); evicted || !reflect.DeepEqual(after, base) || !after.tooOld(3) || after.tooOld(9) {
		t.Fatalf("capacity must defer receipt eviction, not retire an unseen gap: %#v", after)
	}
	after, ok := base.retire(2, 1)
	if !ok || !after.tooOld(2) || !after.tooOld(3) || base.tooOld(2) {
		t.Fatalf("adjacent retirement must fit without mutating input: %#v", after)
	}
	after, ok = after.retire(1, 1)
	if !ok || after.Through != 3 || len(after.Sparse) != 0 {
		t.Fatalf("compaction should leave room for future ranges: %#v", after)
	}
	if _, ok := after.retire(0, 1); ok {
		t.Fatal("sequence numbers start at one")
	}
	if _, ok := (operationRetirement{}).retire(2, 0); ok {
		t.Fatal("no room for sparse retirement")
	}
}

func TestOperationRetirementDoesNotWrapAtLargestSequence(t *testing.T) {
	state := operationRetirement{Through: math.MaxUint64 - 2}
	state, ok := state.retire(math.MaxUint64, 1)
	if !ok || !state.tooOld(math.MaxUint64) || state.tooOld(math.MaxUint64-1) {
		t.Fatalf("last sequence must not retire an outstanding previous sequence: %#v", state)
	}
	state, ok = state.retire(math.MaxUint64-1, 1)
	if !ok || state.Through != math.MaxUint64 || len(state.Sparse) != 0 || state.tooOld(0) {
		t.Fatalf("largest retirement floor must not wrap: %#v", state)
	}
}

func TestOperationRetirementMatchesExactSetUnderEverySmallArrivalOrder(t *testing.T) {
	const n = 6
	var visit func(operationRetirement, uint64)
	visit = func(state operationRetirement, retired uint64) {
		t.Helper()
		for i := uint64(0); i <= n+1; i++ {
			if state.tooOld(i) != (retired&(1<<i) != 0) {
				t.Fatalf("sequence %d: bitmap=%07b, journal=%#v", i, retired, state)
			}
		}
		for seq := uint64(1); seq <= n; seq++ {
			bit := uint64(1) << seq
			if retired&bit != 0 {
				continue
			}
			next, ok := state.retire(seq, n/2)
			if !ok {
				t.Fatalf("at most %d disjoint sparse intervals possible for %d values, state=%#v seq=%d", n/2, n, state, seq)
			}
			visit(next, retired|bit)
		}
	}
	visit(operationRetirement{}, 0)
}

func TestOperationRetirementRejectsCorruptSequenceRanges(t *testing.T) {
	for _, state := range []operationRetirement{
		{Through: 4, Sparse: []operationSequenceRange{{0, 9}}},
		{Through: 4, Sparse: []operationSequenceRange{{5, 6}}},
		{Through: 4, Sparse: []operationSequenceRange{{7, 6}}},
		{Through: 4, Sparse: []operationSequenceRange{{7, 8}, {8, 10}}},
	} {
		got, ok := state.retire(11, 3)
		if ok || !reflect.DeepEqual(got, state) {
			t.Fatalf("corrupt durable state must fail closed: %#v => %#v", state, got)
		}
	}
}
