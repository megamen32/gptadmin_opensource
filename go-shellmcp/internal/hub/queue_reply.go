package hub

import (
	"bytes"
	"encoding/json"
	"errors"
)

// ErrInvalidQueueEnv describes only the wire shape. It never contains a
// variable name or value, and the returned job is not executable.
var ErrInvalidQueueEnv = errors.New("queue_invalid_env: expected string environment values")

var errInvalidQueueReply = errors.New("invalid queue reply")

func queueEnvironment(raw json.RawMessage) (map[string]string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, true
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil, false
	}
	out := make(map[string]string, len(entries))
	for key, rawValue := range entries {
		value := bytes.TrimSpace(rawValue)
		if len(value) == 0 || value[0] != '"' {
			return nil, false
		}
		var str string
		if json.Unmarshal(value, &str) != nil {
			return nil, false
		}
		out[key] = str
	}
	return out, true
}

func decodeQueueReply(body []byte) (QueueJob, bool, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 || bytes.Equal(body, []byte("{}")) {
		return QueueJob{}, false, nil
	}
	var wire struct {
		QueueJob
		Env json.RawMessage `json:"env"`
	}
	if json.Unmarshal(body, &wire) != nil {
		return QueueJob{}, false, errInvalidQueueReply
	}
	env, ok := queueEnvironment(wire.Env)
	if !ok {
		if wire.ID == "" || len(wire.OriginalCommand) != 0 {
			return QueueJob{}, false, errInvalidQueueReply
		}
		return QueueJob{ID: wire.ID, DurableOffer: wire.DurableOffer, OperationID: wire.OperationID}, false, ErrInvalidQueueEnv
	}
	wire.QueueJob.Env = env
	return wire.QueueJob, wire.ID != "" && (wire.Cmd != "" || wire.ToolName != ""), nil
}
