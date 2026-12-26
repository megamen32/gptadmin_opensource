package hub

import (
	"context"
	"encoding/json"
	"log"
)

// The access snapshot travels only from the enrolled writer to its readers. A
// sign-in refreshed while another Hub leads would not come back with it, so
// the latest refresh of a connection is also an ordinary shared record. It
// holds a digest, never the token. Nobody votes on it.
const refreshRecords = "oauth_refresh"

type refreshRecord struct {
	ID, Digest      string
	Issued, Expires int64
}

// shareRefresh runs after the refresh is saved here: a neighbour must never
// know a token that this Hub could still fail to give out.
func (s *Server) shareRefresh(record managedMCPToken) {
	if s.ordered == nil || s.ordered.OrderedLwwStore == nil {
		return
	}
	value := orderedJSON(refreshRecord{record.ID, record.TokenDigest, record.IssuedAt, record.ExpiresAt})
	if _, err := s.ordered.Put(context.Background(), refreshRecords, stableManagedConnectionID(record), value, 0); err != nil {
		log.Printf("a refreshed sign-in stays on this Hub only: %v", err)
	}
}

func (s *Server) sharedRefresh(connection string) (refreshRecord, bool) {
	var next refreshRecord
	record, ok, err := s.ordered.Get(context.Background(), refreshRecords, connection)
	valid := err == nil && ok && json.Unmarshal(record.Value, &next) == nil && next.ID != "" && next.Digest != ""
	return next, valid
}

// learnRefreshesLocked replaces each live refresh token of the client that
// another Hub has already exchanged. It inherits the rights held here, so a
// connection revoked here stays revoked.
func (s *Server) learnRefreshesLocked(client string) error {
	if s.ordered == nil || s.ordered.OrderedLwwStore == nil {
		return nil
	}
	learned := map[string]managedMCPToken{}
	for _, old := range s.managedMCP {
		if old.TokenKind != "oauth_refresh" || old.ClientID != client || old.RevokedAt != 0 {
			continue
		}
		next, ok := s.sharedRefresh(stableManagedConnectionID(old))
		if _, known := s.managedMCP[next.ID]; !ok || known || next.Issued <= old.IssuedAt || next.Issued >= old.ExpiresAt {
			continue
		}
		fresh := old
		fresh.ID, fresh.TokenDigest, fresh.TokenValue = next.ID, next.Digest, ""
		fresh.IssuedAt, fresh.ExpiresAt, fresh.ConnectionID = next.Issued, next.Expires, stableManagedConnectionID(old)
		old.RevokedAt, old.TokenValue = next.Issued, ""
		learned[old.ID], learned[fresh.ID] = old, fresh
	}
	if len(learned) == 0 {
		return nil
	}
	for id, record := range learned {
		s.managedMCP[id] = record
	}
	return s.saveManagedMCPStateLocked()
}
