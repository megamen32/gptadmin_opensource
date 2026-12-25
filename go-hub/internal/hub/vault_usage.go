package hub

import (
	"context"
	"maps"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

type vaultUsesKey struct{}
type vaultUses struct {
	decoys                              []string // references of decoys whose value was read
	ids                                 []string
	actor, destination, command, method string
	// echoLabels names the values this node received from the writer: value to
	// the key the caller used. Kept in memory only, never in an audit record.
	echoLabels map[string]string
}

var vaultDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (u *vaultUses) add(id string) {
	if u != nil && vaultDigest.MatchString(id) && !containsString(u.ids, id) {
		u.ids = append(u.ids, id)
	}
}
func (u *vaultUses) nameEcho(value, key string) {
	if u == nil || value == "" || !visibleMarkPattern.MatchString(secretMarkText(key)) {
		return
	}
	if u.echoLabels == nil {
		u.echoLabels = map[string]string{}
	}
	if old, exists := u.echoLabels[value]; !exists || key < old {
		u.echoLabels[value] = key
	}
}

// requestEchoLabels copies the labels for the job this request creates.
func requestEchoLabels(r *http.Request) map[string]string {
	if u := requestVaultUses(r); u != nil {
		return maps.Clone(u.echoLabels)
	}
	return nil
}

// attachedEchoMark is the text shown for a value the job carries: the key the
// caller used when this node got the value from the writer, else hidden.
func attachedEchoMark(labels map[string]string, value string) string {
	if key := labels[value]; key != "" {
		return secretMarkText(key)
	}
	return secretMarkText(hiddenMarkKey)
}
func requestVaultUses(r *http.Request) *vaultUses {
	if r == nil {
		return nil
	}
	u, _ := r.Context().Value(vaultUsesKey{}).(*vaultUses)
	return u
}
func withVaultUses(r *http.Request, target, tool string) *http.Request {
	if r == nil {
		return nil
	}
	actor := "unknown"
	if c := taskCallerFromRequest(r); c != nil {
		actor = firstNonEmpty(c.ConnectionID, c.ClientID, c.Subject, "unknown")
	}
	method := "placeholder"
	if tool == "shell_exec" {
		method = "environment"
	}
	// Neither user-controlled target names nor caller labels belong in the audit.
	u := &vaultUses{actor: sha256Hex([]byte(actor)), destination: sha256Hex([]byte(target)), command: sha256Hex([]byte(tool)), method: method}
	return r.WithContext(context.WithValue(r.Context(), vaultUsesKey{}, u))
}
func (s *SecretStore) resolveUsed(ref, owner string, u *vaultUses) (string, error) {
	value, err := s.Resolve(ref, owner)
	if err == nil && adminSecretOwner(owner) {
		u.add(sha256Hex([]byte(ref)))
		if owner == decoyVault && u != nil {
			u.decoys = append(u.decoys, ref)
		}
	}
	return value, err
}
func (s *Server) recordVaultUsesLocked(r *http.Request, id string) {
	u := requestVaultUses(r)
	if u == nil {
		return
	}
	for _, key := range u.ids {
		s.addAuditLocked("vault_pending", map[string]any{"vault_id": key, "job_id": id, "actor": u.actor, "destination": u.destination, "command": u.command, "method": u.method})
	}
}

type vaultUsage struct {
	Time        string `json:"time"`
	Actor       string `json:"actor"`
	Method      string `json:"method"`
	Destination string `json:"destination"`
	Command     string `json:"command"`
	Outcome     string `json:"outcome"`
}

func vaultOutcome(status string, result any) string {
	switch status {
	case "completed":
		if intFromAny(mapValue(result)["returncode"]) != 0 || mapValue(result)["isError"] == true {
			return "failed"
		}
		return "completed"
	case "failed", "cancelled", "running", "queued":
		return status
	}
	return "unresolved"
}
func (s *Server) vaultHistory(w http.ResponseWriter, ref string) {
	if s.secretStore.visibleOwner(ref, []string{"", "owner"}) == "" {
		writeJSON(w, 404, map[string]any{"detail": "not found"})
		return
	}
	events, err := s.auditSnapshot()
	if err != nil {
		writeJSON(w, 503, map[string]any{"detail": "audit unavailable"})
		return
	}
	key := sha256Hex([]byte(ref))
	rows := []vaultUsage{}
	ids := []string{}
	seen := map[string]bool{}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		f := e.Fields
		if e.Name != "vault_pending" || f["vault_id"] != key {
			continue
		}
		id := firstString(f, "job_id")
		method := firstString(f, "method")
		if id == "" || seen[id] || (method != "environment" && method != "placeholder") {
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, e.Time); err != nil {
			continue
		}
		label := func(k string) string {
			v := firstString(f, k)
			if !vaultDigest.MatchString(v) {
				return "unknown"
			}
			return strings.ToLower(v[:16])
		}
		rows = append(rows, vaultUsage{e.Time, label("actor"), method, label("destination"), label("command"), "unresolved"})
		ids = append(ids, id)
		seen[id] = true
	}
	s.mu.Lock()
	if len(ids) > 0 && s.refreshTaskRecordsLocked(ids...) == nil {
		for i, id := range ids {
			if j := s.shellJobs[id]; j != nil {
				if j.StartedAt <= 0 {
					rows[i].Outcome = "not_started"
				} else {
					rows[i].Time = time.Unix(0, int64(j.StartedAt*1e9)).UTC().Format(time.RFC3339)
					rows[i].Outcome = vaultOutcome(j.Status, j.Result)
				}
			} else if j := s.relayJobs[id]; j != nil {
				if j.StartedAt <= 0 {
					rows[i].Outcome = "not_started"
				} else {
					rows[i].Time = time.Unix(0, int64(j.StartedAt*1e9)).UTC().Format(time.RFC3339)
					rows[i].Outcome = vaultOutcome(j.Status, j.Result)
				}
			}
		}
	}
	s.mu.Unlock()
	started := rows[:0]
	for _, row := range rows {
		if row.Outcome != "not_started" {
			started = append(started, row)
		}
	}
	remote, trackingSince, lastUse, err := s.remoteVaultHistory(key)
	if err != nil {
		writeJSON(w, 503, map[string]any{"detail": "audit unavailable"})
		return
	}
	started = append(started, remote...)
	independent, err := s.independentVaultHistory(key)
	if err != nil {
		writeJSON(w, 503, map[string]any{"detail": "audit unavailable"})
		return
	}
	started = append(started, independent...)
	independentSince, independentLast, err := s.independentVaultLastUse(key)
	if err != nil {
		writeJSON(w, 503, map[string]any{"detail": "audit unavailable"})
		return
	}
	if independentSince != "" && (trackingSince == "" || independentSince < trackingSince) {
		trackingSince = independentSince
	}
	if independentLast > lastUse {
		lastUse = independentLast
	}
	sort.SliceStable(started, func(i, j int) bool { return started[i].Time > started[j].Time })
	writeJSON(w, 200, map[string]any{"events": started, "window": "recent", "tracking_since": trackingSince, "last_use": lastUse, "coverage": "incomplete"})
}
