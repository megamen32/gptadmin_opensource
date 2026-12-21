package quorum

import "errors"

var ErrRosterLimited = errors.New("ordered roster unavailable, expired or stale: read and existing rights only")

// RosterState is a read-only snapshot. The zero value is standalone mode.
type RosterState struct {
	Serial      uint64
	ConfirmedAt int64
	ExpiresAt   int64
	Limited     bool
	Members     map[string]bool
}

func (r RosterState) Allows(id string) bool {
	return id != "" && (r.Members[id] || (r.Serial == 0 && !r.Limited && r.Members == nil))
}

func (r RosterState) Accepts(record ControlRecord) bool {
	// Operation receipts confer no rights and still prevent duplicate work after rotation.
	return r.Allows(record.NodeID) && (record.Namespace == "idempotency" || !r.Limited && record.RosterSerial == r.Serial)
}

// BindRoster runs during startup before publishing the store to other goroutines.
func (s *OrderedLwwStore) BindRoster(snapshot func() RosterState) { s.roster = snapshot }

func (s *OrderedLwwStore) RosterState() RosterState {
	if s == nil || s.roster == nil {
		return RosterState{}
	}
	return s.roster()
}

func (s *OrderedLwwStore) installLocalLocked(record ControlRecord) (ControlRecord, error) {
	r := s.RosterState()
	if r.Limited || !r.Allows(record.NodeID) {
		return ControlRecord{}, ErrRosterLimited
	}
	record.RosterSerial = r.Serial
	return record, s.installLocked([]ControlRecord{record})
}
