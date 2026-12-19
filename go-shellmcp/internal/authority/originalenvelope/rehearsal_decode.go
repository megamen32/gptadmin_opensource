package originalenvelope

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

var errRehearsalEncoding = errors.New("invalid rehearsal original command encoding")

// DecodeRehearsalEnvelope parses the exact internal fixture representation.
// Its result is unverified and confers no authority. The draft codec must
// not be used by production ingress.
func DecodeRehearsalEnvelope(raw []byte) (Envelope, error) {
	var envelope Envelope
	if len(raw) == 0 || !operationwire.OriginalCommandSizeAllowed(raw) || json.Unmarshal(raw, &envelope) != nil {
		return Envelope{}, errRehearsalEncoding
	}
	canonical, err := json.Marshal(envelope)
	if err != nil || !bytes.Equal(canonical, raw) {
		return Envelope{}, errRehearsalEncoding
	}
	return envelope, nil
}
