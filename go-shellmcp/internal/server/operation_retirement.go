package server

import "sort"

type operationSequenceRange struct {
	First uint64
	Last  uint64
}

// operationRetirement records exactly the sequences whose receipts were
// retired, without treating earlier unseen deliveries as duplicates.
type operationRetirement struct {
	Through uint64
	Sparse  []operationSequenceRange
}

func (state operationRetirement) tooOld(seq uint64) bool {
	if seq == 0 {
		return false
	}
	if seq <= state.Through {
		return true
	}
	i := sort.Search(len(state.Sparse), func(i int) bool { return state.Sparse[i].Last >= seq })
	return i < len(state.Sparse) && state.Sparse[i].First <= seq
}

func sequenceGap(before, after uint64) bool {
	return before < after && after-before > 1
}

func (state operationRetirement) valid(maxRanges uint64) bool {
	if uint64(len(state.Sparse)) > maxRanges {
		return false
	}
	previous := state.Through
	for _, span := range state.Sparse {
		if span.First > span.Last || !sequenceGap(previous, span.First) {
			return false
		}
		previous = span.Last
	}
	return true
}

// retire plans receipt eviction; the caller must keep the original receipt if
// false, or persist the new watermark atomically with removing it if true.
func (state operationRetirement) retire(seq, maxRanges uint64) (operationRetirement, bool) {
	if seq == 0 || !state.valid(maxRanges) {
		return state, false
	}
	if state.tooOld(seq) {
		return state, true
	}
	next := operationRetirement{Through: state.Through, Sparse: make([]operationSequenceRange, 0, len(state.Sparse)+1)}
	pending := operationSequenceRange{First: seq, Last: seq}
	for _, span := range state.Sparse {
		if pending.First == 0 || sequenceGap(span.Last, pending.First) {
			next.Sparse = append(next.Sparse, span)
		} else if sequenceGap(pending.Last, span.First) {
			next.Sparse = append(next.Sparse, pending, span)
			pending = operationSequenceRange{}
		} else {
			pending.First = min(pending.First, span.First)
			pending.Last = max(pending.Last, span.Last)
		}
	}
	if pending.First != 0 {
		next.Sparse = append(next.Sparse, pending)
	}
	if len(next.Sparse) != 0 && !sequenceGap(next.Through, next.Sparse[0].First) {
		next.Through = next.Sparse[0].Last
		next.Sparse = next.Sparse[1:]
	}
	if uint64(len(next.Sparse)) > maxRanges {
		return state, false
	}
	return next, true
}
