package server

import "github.com/megamen32/gptadmin/go-shellmcp/internal/authority"

// openV06NamedReceiver composes explicitly provisioned private owner trust
// and an independently trusted local named-service association. Normal
// server startup intentionally does not call this candidate initialization.
func (s *Server) openV06NamedReceiver(path string, check authority.V06LocalServiceAssociation) (*authority.V06LocalRightsReceiver, error) {
	store, err := s.openExplicitV06Rights(path)
	if err != nil || store == nil {
		return nil, err
	}
	return store.BindV06LocalRightsReceiver(check)
}
