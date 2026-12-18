package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type clientAccessInventoryRow struct {
	managedMCPToken
	BindingRevision  uint64                        `json:"binding_revision"`
	Capabilities     clientAccessCapabilitiesValue `json:"capabilities"`
	CredentialsCount int                           `json:"credentials_count"`
	LastSeenAt       *int64                        `json:"last_seen_at"`
	LastSeenCoverage string                        `json:"last_seen_coverage"`
}
type clientAccessPageOptions struct {
	State, Query, Cursor string
	Limit                int
}
type clientAccessPage struct {
	Clients    []clientAccessInventoryRow `json:"clients"`
	Total      int                        `json:"total"`
	TotalExact bool                       `json:"total_exact"`
	Snapshot   string                     `json:"snapshot"`
	NextCursor string                     `json:"next_cursor,omitempty"`
}
type clientAccessCursor struct {
	Snapshot string `json:"snapshot"`
	Offset   int    `json:"offset"`
}

// Only successful, node-recorded authentication establishes contact.
// Missing events are unknown, never "never used". Issuance metadata is not
// substituted for contact, and a shared display name cannot join credentials.
func clientAccessLastSeen(events []auditEvent, now int64) map[string]int64 {
	seen := map[string]int64{}
	for _, event := range events {
		if event.Name != "mcp_auth_ok" && event.Name != "ctl_auth_ok" && event.Name != "oauth_token_ok" && event.Name != "oauth_refresh_ok" {
			continue
		}
		stamp, err := time.Parse(time.RFC3339Nano, event.Time)
		if err != nil || stamp.Unix() > now {
			continue
		}
		claims, _ := event.Fields["jwt_claims"].(map[string]any)
		jti := firstString(claims, "jti")
		key := ""
		if jti != "" {
			key = "managed:" + jti
		} else if event.Name == "oauth_token_ok" || event.Name == "oauth_refresh_ok" {
			if id := firstString(event.Fields, "client_id"); id != "" {
				key = "oauth:" + id
			}
		} else if firstString(event.Fields, "auth_kind") == "oauth_jwt" {
			if id := oauthConnectionID(claims); id != "" {
				key = "oauth:" + id
			}
		}
		if key != "" && stamp.Unix() > seen[key] {
			seen[key] = stamp.Unix()
		}
	}
	return seen
}
func clientAccessInventory(bundle authSnapshot, owner, writer, canInspect bool, seen map[string]int64, now int64) []clientAccessInventoryRow {
	rows := make([]clientAccessInventoryRow, 0, len(bundle.Tokens.Tokens)+len(bundle.Clients.Clients))
	history := map[string]int{}
	for _, record := range bundle.Tokens.Tokens {
		if record.TokenKind == "oauth_refresh" {
			id := record.OAuthBindingID
			if id == "" {
				id = record.ClientID
			}
			history[id]++
		}
	}
	appendRow := func(record managedMCPToken) {
		current, err := clientAccessCurrent(bundle, record.ID, now)
		if err != nil {
			return
		}
		record.Role = current.Role
		record.Status = current.State
		record.AccessMode = current.AccessMode
		row := clientAccessInventoryRow{managedMCPToken: record, BindingRevision: current.BindingRevision,
			Capabilities: clientAccessCapabilities(bundle, record.ID, owner, writer, canInspect, now), LastSeenCoverage: "unavailable"}
		key := "managed:" + record.ID
		if record.TokenKind == "oauth" {
			row.CredentialsCount = history[record.ID]
			key = "oauth:" + record.ID
		}
		if at, ok := seen[key]; ok {
			row.LastSeenAt = &at
			row.LastSeenCoverage = "observed_in_loaded_audit"
		}
		rows = append(rows, row)
	}
	for _, record := range bundle.Tokens.Tokens {
		if record.TokenKind != "oauth_refresh" && record.TokenKind != "legacy_ctl" {
			appendRow(record)
		}
	}
	for id, client := range bundle.Clients.Clients {
		appendRow(oauthClientInventory(client, id))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows
}
func paginateClientAccess(rows []clientAccessInventoryRow, options clientAccessPageOptions) (clientAccessPage, *clientAccessError) {
	if options.State == "" {
		options.State = "active"
	}
	if options.State != "active" && options.State != "inactive" && options.State != "all" {
		return clientAccessPage{}, accessChangeError(400, "invalid_state", "state must be active, inactive or all")
	}
	if options.Limit == 0 {
		options.Limit = 100
	}
	if options.Limit < 1 || options.Limit > 200 {
		return clientAccessPage{}, accessChangeError(400, "invalid_limit", "limit must be 1..200")
	}
	if len(options.Query) > 256 || len(options.Cursor) > 1024 {
		return clientAccessPage{}, accessChangeError(400, "invalid_query", "query or cursor is too long")
	}
	query := strings.ToLower(strings.TrimSpace(options.Query))
	filtered := make([]clientAccessInventoryRow, 0, len(rows))
	for _, row := range rows {
		inactive := row.Status == "revoked" || row.Status == "expired"
		if options.State == "active" && inactive || options.State == "inactive" && !inactive {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(row.ID+" "+row.ClientID+" "+row.BootstrapLabel), query) {
			continue
		}
		filtered = append(filtered, row)
	}
	// Contact observations may advance while a user pages through a fixed
	// connection revision. They do not alter membership or mutation authority.
	fingerprintRows := append([]clientAccessInventoryRow(nil), filtered...)
	for i := range fingerprintRows {
		fingerprintRows[i].LastSeenAt = nil
		fingerprintRows[i].LastSeenCoverage = ""
	}
	raw, _ := json.Marshal(struct {
		Rows         []clientAccessInventoryRow
		State, Query string
	}{fingerprintRows, options.State, query})
	digest := sha256.Sum256(raw)
	snapshot := hex.EncodeToString(digest[:])
	offset := 0
	if options.Cursor != "" {
		data, err := base64.RawURLEncoding.DecodeString(options.Cursor)
		var cursor clientAccessCursor
		if err != nil || json.Unmarshal(data, &cursor) != nil || cursor.Offset < 0 || cursor.Offset > len(filtered) {
			return clientAccessPage{}, accessChangeError(400, "invalid_cursor", "invalid cursor")
		}
		if cursor.Snapshot != snapshot {
			return clientAccessPage{}, accessChangeError(409, "snapshot_changed", "connection inventory changed; reload the first page")
		}
		offset = cursor.Offset
	}
	end := min(len(filtered), offset+options.Limit)
	page := clientAccessPage{Clients: filtered[offset:end], Total: len(filtered), TotalExact: true, Snapshot: snapshot}
	if end < len(filtered) {
		data, _ := json.Marshal(clientAccessCursor{snapshot, end})
		page.NextCursor = base64.RawURLEncoding.EncodeToString(data)
	}
	return page, nil
}
func (s *Server) adminLogicalConnections(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]any{"detail": "GET required"})
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeJSON(w, 400, map[string]any{"detail": "invalid limit"})
			return
		}
		limit = parsed
	}
	if err := s.refreshAccessState(); err != nil {
		writeJSON(w, 503, map[string]any{"detail": "access state unavailable"})
		return
	}
	control := s.ownerMayGrantFullInspection(r)
	s.mu.Lock()
	now := s.now().Unix()
	bundle := authSnapshot{Tokens: &managedMCPTokenState{Tokens: s.managedMCP}, Clients: &oauthClientsState{Clients: s.oauthClients}, Profiles: &accessProfilesState{Profiles: s.accessProfiles}}
	owner := clientAccessOwnerActor(s.bindingOwnerLocked(r, control), bundle, requestAccessMode(r) == accessModeReadonly, now) != ""
	writer := s.authContinuityEnabled() && s.authInitialized && !s.authState.Pending && s.authWriteErrorLocked() == nil
	rows := clientAccessInventory(bundle, owner, writer, control, clientAccessLastSeen(s.audit, now), now)
	if oauthOnboardedRequest(r) {
		actor, grant := s.oauthDelegateLocked(r)
		if grant == nil {
			s.mu.Unlock()
			writeJSON(w, 403, map[string]any{"detail": "connection management is not delegated"})
			return
		}
		allowed := rows[:0]
		for _, row := range rows {
			if s.delegatedTargetAllowedLocked(actor, row.ID) {
				allowed = append(allowed, row)
			}
		}
		rows = allowed
	}
	s.mu.Unlock()
	page, failure := paginateClientAccess(rows, clientAccessPageOptions{State: r.URL.Query().Get("state"), Query: r.URL.Query().Get("q"), Cursor: r.URL.Query().Get("cursor"), Limit: limit})
	if failure != nil {
		writeClientAccessFailure(w, failure, "")
		return
	}
	writeJSON(w, 200, page)
}

// Old clients keep their bodyless and empty-JSON DELETE contract. Any explicit
// operation field uses the durable conditional transaction, even if its value
// is empty or false; malformed conditions must never become unconditional.
func (s *Server) adminClientDeleteDispatch(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete && r.Body != nil && r.ContentLength != 0 && !oauthOnboardedRequest(r) {
		id, failure := clientAccessIDFromPath(r.URL.Path, "/admin/api/clients/")
		if failure != nil {
			writeClientAccessFailure(w, failure, "")
			return
		}
		var raw json.RawMessage
		if err := readBoundedJSON(r, &raw); err != nil {
			writeJSON(w, 400, map[string]any{"detail": err.Error()})
			return
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			writeJSON(w, 400, map[string]any{"detail": "DELETE body must be an object or null"})
			return
		}
		if len(fields) == 0 {
			s.trackAccessOperation(s.adminClientDelete)(w, r)
			return
		}
		var input clientAccessRequest
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			writeJSON(w, 400, map[string]any{"detail": err.Error()})
			return
		}
		input.Revoke = true
		s.serveClientAccess(w, r, id, input)
		return
	}
	s.trackAccessOperation(s.adminClientDelete)(w, r)
}

func clientAccessCredentials(bundle authSnapshot, id string, now int64) []clientAccessInventoryRow {
	rows := []clientAccessInventoryRow{}
	for _, record := range bundle.Tokens.Tokens {
		connection := record.OAuthBindingID
		if connection == "" {
			connection = record.ClientID
		}
		if record.TokenKind != "oauth_refresh" || connection != id {
			continue
		}
		record.Status = "active"
		if record.RevokedAt != 0 {
			record.Status = "revoked"
		} else if record.ExpiresAt > 0 && record.ExpiresAt <= now {
			record.Status = "expired"
		}
		cap := clientAccessCapabilitiesValue{AllowedLevels: []string{}, AvailableProfiles: []clientAccessProfileRef{}, EditableConstraints: []string{}, UnavailableReasons: map[string]string{"change": "credential_history", "revoke": "credential_history"}}
		rows = append(rows, clientAccessInventoryRow{managedMCPToken: record, BindingRevision: record.BindingRevision, Capabilities: cap, LastSeenCoverage: "unavailable"})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].IssuedAt != rows[j].IssuedAt {
			return rows[i].IssuedAt > rows[j].IssuedAt
		}
		return rows[i].ID < rows[j].ID
	})
	return rows
}
func (s *Server) adminConnectionCredentials(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]any{"detail": "GET required"})
		return
	}
	id := r.URL.Query().Get("client_id")
	if id == "" || len(id) > accessProfileMaxStringBytes {
		writeJSON(w, 400, map[string]any{"detail": "exact client_id is required"})
		return
	}
	if err := s.refreshAccessState(); err != nil {
		writeJSON(w, 503, map[string]any{"detail": "access state unavailable"})
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			writeJSON(w, 400, map[string]any{"detail": "invalid limit"})
			return
		}
		limit = value
	}
	s.mu.Lock()
	if oauthOnboardedRequest(r) {
		actor, grant := s.oauthDelegateLocked(r)
		if grant == nil || !s.delegatedTargetAllowedLocked(actor, id) {
			s.mu.Unlock()
			writeJSON(w, 403, map[string]any{"detail": "connection history is not delegated"})
			return
		}
	}
	_, exists := s.oauthClients[id]
	bundle := authSnapshot{Tokens: &managedMCPTokenState{Tokens: s.managedMCP}, Clients: &oauthClientsState{Clients: s.oauthClients}}
	rows := clientAccessCredentials(bundle, id, s.now().Unix())
	s.mu.Unlock()
	if !exists {
		writeJSON(w, 404, map[string]any{"detail": "OAuth connection not found"})
		return
	}
	page, failure := paginateClientAccess(rows, clientAccessPageOptions{State: "all", Cursor: r.URL.Query().Get("cursor"), Limit: limit})
	if failure != nil {
		writeClientAccessFailure(w, failure, "")
		return
	}
	writeJSON(w, 200, page)
}
