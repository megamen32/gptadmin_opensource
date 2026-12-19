package operationwire

import (
	"math"
	"strings"
	"testing"
)

func TestSequenceCanonicalTextOnly(t *testing.T) {
	for _, raw := range []string{"", "0", "01", "+1", "-1", "1.0", "1e3", " 1", "1 ", "18446744073709551616"} {
		if _, ok := Sequence(raw); ok {
			t.Errorf("accepted %q", raw)
		}
	}
	e := Envelope{Stream: strings.Repeat("a", 64), Sequence: math.MaxUint64, Request: strings.Repeat("b", 64)}
	got, ok := Parse(e.String())
	if !ok || got != e || got.Shard() != 0xaa {
		t.Fatalf("bad exact wire round trip: %#v %v", got, ok)
	}
}
