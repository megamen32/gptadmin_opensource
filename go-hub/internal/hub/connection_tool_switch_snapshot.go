package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
)

// Tool switches travel inside the access snapshot but outside its checksums.
// An earlier version drops the field before it checks them; counted in, one
// switch would make such a Node refuse the snapshot, revocations included.
// The writer tracks the switches by a digest of their own instead.

// withoutToolSwitches returns the bundle as an earlier version reads it. The
// given bundle is left as it is.
func withoutToolSwitches(bundle authSnapshot) authSnapshot {
	if toolSwitchDigest(bundle) == "" {
		return bundle
	}
	if bundle.Tokens != nil {
		tokens := *bundle.Tokens
		tokens.Tokens = maps.Clone(tokens.Tokens)
		for id, record := range tokens.Tokens {
			record.DisabledTools = nil
			tokens.Tokens[id] = record
		}
		bundle.Tokens = &tokens
	}
	if bundle.Clients != nil {
		clients := *bundle.Clients
		clients.Clients = maps.Clone(clients.Clients)
		for id, record := range clients.Clients {
			record.DisabledTools = nil
			clients.Clients[id] = record
		}
		bundle.Clients = &clients
	}
	return bundle
}

// toolSwitchDigest identifies every switch in the bundle; no switch is "".
func toolSwitchDigest(bundle authSnapshot) string {
	switches := map[string][]string{}
	if bundle.Tokens != nil {
		for id, record := range bundle.Tokens.Tokens {
			if len(record.DisabledTools) > 0 {
				switches["token/"+id] = record.DisabledTools
			}
		}
	}
	if bundle.Clients != nil {
		for id, record := range bundle.Clients.Clients {
			if len(record.DisabledTools) > 0 {
				switches["client/"+id] = record.DisabledTools
			}
		}
	}
	if len(switches) == 0 {
		return ""
	}
	data, _ := json.Marshal(switches)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// controlSnapshotChecksum covers what every version of a reader keeps.
func controlSnapshotChecksum(snapshot controlSnapshot) string {
	inner, _ := json.Marshal(map[string]any{"bundle": withoutToolSwitches(snapshot.Bundle), "instruction_sets": snapshot.InstructionSets})
	return hashNodeSecret(string(inner))
}
