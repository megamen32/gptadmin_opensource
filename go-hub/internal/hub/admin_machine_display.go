package hub

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const machineDisplayLimit = 1024 * 1024

var errMachineDisplayConflict = errors.New("machine preferences changed; reload them before saving")

type machineDisplayState struct {
	Revision uint64            `json:"revision"`
	Aliases  map[string]string `json:"aliases,omitempty"`
	Groups   map[string]string `json:"groups,omitempty"`
}

type machineDisplayMutation struct {
	Action        string  `json:"action"`
	MachineID     string  `json:"machine_id"`
	PeerMachineID string  `json:"peer_machine_id,omitempty"`
	Alias         string  `json:"alias,omitempty"`
	Revision      *uint64 `json:"revision"`
	Confirmed     bool    `json:"confirmed,omitempty"`
}

func (s *Server) machineDisplayPath() string {
	if s.cfg.ConfigDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.ConfigDir, "machine-display.json")
}

func machineDisplayKey(row map[string]any, state machineDisplayState) string {
	id := firstString(row, "machine_id")
	if group := state.Groups[id]; group != "" {
		return group
	}
	if group := firstString(row, "physical_machine_id"); group != "" {
		return group
	}
	return id
}

func applyMachineDisplay(rows []map[string]any, state machineDisplayState) {
	for _, row := range rows {
		if row["identity_verified"] != true {
			continue
		}
		id := firstString(row, "machine_id")
		if group := state.Groups[id]; group != "" {
			row["physical_machine_id"] = group
			row["physical_machine_source"] = "owner_confirmed"
		}
		if alias := state.Aliases[machineDisplayKey(row, state)]; alias != "" {
			row["display_alias"] = alias
		}
	}
}

func machineDisplayEligible(rows map[string]map[string]any, id string) bool {
	row := rows[id]
	return row != nil && row["identity_verified"] == true && row["primary_available"] == true
}

func nextMachineDisplayState(prev machineDisplayState, rows map[string]map[string]any, req machineDisplayMutation, newGroup string) (machineDisplayState, error) {
	if req.Revision == nil {
		return prev, errors.New("machine display revision is required")
	}
	if *req.Revision != prev.Revision {
		return prev, errMachineDisplayConflict
	}
	if !machineDisplayEligible(rows, req.MachineID) {
		return prev, errors.New("machine does not have a verified current identity")
	}
	next := machineDisplayState{Revision: prev.Revision + 1, Aliases: cloneAccessRecords(prev.Aliases), Groups: cloneAccessRecords(prev.Groups)}
	row := rows[req.MachineID]
	switch req.Action {
	case "rename":
		name := strings.TrimSpace(req.Alias)
		if utf8.RuneCountInString(name) > 80 || strings.ContainsFunc(name, unicode.IsControl) {
			return prev, errors.New("machine name must be at most 80 characters without control characters")
		}
		key := machineDisplayKey(row, prev)
		if name == "" {
			delete(next.Aliases, key)
		} else {
			next.Aliases[key] = name
		}
	case "associate":
		if !req.Confirmed || req.PeerMachineID == req.MachineID || !machineDisplayEligible(rows, req.PeerMachineID) {
			return prev, errors.New("explicit confirmation and two verified distinct machines are required")
		}
		// An existing group is never silently absorbed or split. Local groups are
		// a separate proof and must not be reinterpreted as remote observations.
		if firstString(row, "physical_machine_id") != "" || firstString(rows[req.PeerMachineID], "physical_machine_id") != "" {
			return prev, errors.New("locally proven instances cannot be reassigned")
		}
		if prev.Groups[req.PeerMachineID] != "" {
			return prev, errors.New("undo the existing peer association before regrouping")
		}
		group := prev.Groups[req.MachineID]
		if group == "" {
			group = newGroup
			if alias := prev.Aliases[req.MachineID]; alias != "" {
				next.Aliases[group] = alias
			}
		}
		next.Groups[req.MachineID], next.Groups[req.PeerMachineID] = group, group
	case "disassociate":
		group := prev.Groups[req.MachineID]
		if !req.Confirmed || group == "" {
			return prev, errors.New("explicit confirmation and an owner-associated group are required")
		}
		for id, other := range next.Groups {
			if other == group {
				delete(next.Groups, id)
			}
		}
		delete(next.Aliases, group)
	default:
		return prev, errors.New("unknown machine display action")
	}
	return next, nil
}

func (s *Server) canManageMachineInventory(r *http.Request) bool {
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	_, bound := AccessProfileFromRequest(r)
	return len(claims) == 0 || (!bound && s.requestHasAdminRole(r))
}

func (s *Server) adminMachineDisplay(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", "PUT")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !s.canManageMachineInventory(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "machine preferences require unscoped administrator access"})
		return
	}
	path := s.machineDisplayPath()
	if path == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "machine preferences storage is unavailable"})
		return
	}
	var req machineDisplayMutation
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid machine display request"})
		return
	}
	var group string
	if req.Action == "associate" {
		var key [32]byte
		if _, err := rand.Read(key[:]); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "machine group ID unavailable"})
			return
		}
		group = "p" + hex.EncodeToString(key[:])
	}
	obs, registered := s.machineObservationsWithPhysicalID(localPhysicalMachineID())
	rows, _ := projectAdminMachines(obs, registered, nowFloat())
	byID := map[string]map[string]any{}
	for _, row := range rows {
		byID[firstString(row, "machine_id")] = row
	}
	status := http.StatusServiceUnavailable
	detail := "machine preferences storage is unavailable"
	var revision uint64
	err := withAccessStateLock(path, func() error {
		var prev machineDisplayState
		if err := readAccessStateJSON(path, machineDisplayLimit, &prev); err != nil {
			return err
		}
		next, err := nextMachineDisplayState(prev, byID, req, group)
		if err != nil {
			status = http.StatusBadRequest
			if errors.Is(err, errMachineDisplayConflict) {
				status = http.StatusConflict
			}
			detail = err.Error()
			return err
		}
		revision = next.Revision
		return writeAccessStateJSON(path, next, machineDisplayLimit)
	})
	if err != nil {
		writeJSON(w, status, map[string]any{"detail": detail})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": revision})
}
