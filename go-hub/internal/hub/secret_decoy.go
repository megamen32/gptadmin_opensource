package hub

import (
	"log"
	"net/http"
)

// A decoy is an ordinary-looking managed secret with a worthless value that no
// real work needs. Reading its value therefore means that somebody is trying
// out the vault. The namespace itself marks the record, so the stored format
// does not change and an older build simply shows decoys to nobody.
const decoyVault = "vault:decoy"

// decoyVisible lets everyone who sees shared secrets see the decoys too.
func decoyVisible(owners []string, sets map[string]string) bool {
	if containsString(owners, sharedVault) {
		return true
	}
	return len(owners) == 2 && (owners[1] == "owner" || sets[owners[1]] != "")
}

// decoyEvent names the connection that read a decoy. It never holds the value.
func decoyEvent(ref string, caller *taskCaller) map[string]any {
	event := map[string]any{"vault_id": sha256Hex([]byte(ref)), "connection_id": "unknown", "client_id": "unknown"}
	if caller != nil {
		event["connection_id"] = firstNonEmpty(caller.ConnectionID, caller.TokenID, "unknown")
		event["client_id"] = firstNonEmpty(caller.ClientID, caller.Subject, "unknown")
	}
	return event
}

// resolveCallerSecret is the only way a caller's request reaches a value. The
// answer for a decoy looks like any other, so the reader does not learn that
// the owner is being told.
func (s *Server) resolveCallerSecret(r *http.Request, key, owner string, uses *vaultUses) (string, error) {
	if uses == nil {
		uses = &vaultUses{}
	}
	before := len(uses.decoys)
	value, err := s.secretStore.resolveVisible(key, secretOwners(r, owner), uses)
	for _, ref := range uses.decoys[before:] {
		event := decoyEvent(ref, taskCallerFromRequest(r))
		s.addSecurityAudit("decoy_secret_used", event)
		log.Printf("SECURITY decoy secret used vault_id=%q connection_id=%q client_id=%q", event["vault_id"], event["connection_id"], event["client_id"])
	}
	return value, err
}
