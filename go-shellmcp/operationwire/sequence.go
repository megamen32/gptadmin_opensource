package operationwire

import (
	"encoding/hex"
	"strconv"
	"strings"
)

// Prefix distinguishes the opt-in sequence journal from legacy opaque IDs.
const Prefix = "seq1."
const Capability = "operation_sequence_v1"

type Envelope struct {
	Stream   string
	Sequence uint64
	Request  string
}

func (e Envelope) String() string {
	return Prefix + e.Stream + "." + strconv.FormatUint(e.Sequence, 10) + "." + e.Request
}

func Digest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := range len(value) {
		c := value[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Sequence parses canonical decimal text without JSON numbers or float64.
func Sequence(s string) (uint64, bool) {
	v, err := strconv.ParseUint(s, 10, 64)
	return v, err == nil && v != 0 && strconv.FormatUint(v, 10) == s
}

func Parse(id string) (Envelope, bool) {
	if len(id) > len(Prefix)+64+1+20+1+64 || !strings.HasPrefix(id, Prefix) {
		return Envelope{}, false
	}
	stream, rest, ok := strings.Cut(strings.TrimPrefix(id, Prefix), ".")
	decimal, request, separated := strings.Cut(rest, ".")
	n, valid := Sequence(decimal)
	if !ok || !separated || !valid || !Digest(stream) || !Digest(request) {
		return Envelope{}, false
	}
	return Envelope{Stream: stream, Sequence: n, Request: request}, true
}

func (e Envelope) Shard() byte {
	b, _ := hex.DecodeString(e.Stream[:2])
	return b[0]
}
