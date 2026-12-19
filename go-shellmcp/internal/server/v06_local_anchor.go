package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
)

type explicitV06LocalAnchor struct {
	domain, executor, owner string
}

// This new private opt-in file has no precedence rules: duplicate, unknown,
// missing, or empty fields cannot silently change the intended trust binding.
func (a *explicitV06LocalAnchor) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	opening, err := d.Token()
	if err != nil || opening != json.Delim('{') {
		return errStandaloneAuthority
	}
	fields := map[string]*string{"domain": &a.domain, "executor": &a.executor, "owner_public_key": &a.owner}
	for d.More() {
		token, err := d.Token()
		name, ok := token.(string)
		dst := fields[name]
		if err != nil || !ok || dst == nil {
			return errStandaloneAuthority
		}
		if d.Decode(dst) != nil || *dst == "" {
			return errStandaloneAuthority
		}
		delete(fields, name)
	}
	closing, err := d.Token()
	if err != nil || closing != json.Delim('}') || len(fields) != 0 {
		return errStandaloneAuthority
	}
	return nil
}

// openExplicitV06Rights initializes only the opt-in local store from a
// separate service-private file. It is not called by normal startup, does
// not read ambient config, and is not an enrollment or grant path.
func (s *Server) openExplicitV06Rights(path string) (*authority.V06RightsStore, error) {
	if path == "" {
		return nil, nil
	}
	if s == nil || s.identity == nil || s.identity.ServerID == "" {
		return nil, errStandaloneAuthority
	}
	var binding explicitV06LocalAnchor
	if err := readStandaloneAuthorityFile(s.cfg.IdentityDir, path, &binding); err != nil {
		return nil, err
	}
	owner, err := security.B64Decode(binding.owner)
	if err != nil || len(owner) != ed25519.PublicKeySize || security.B64(owner) != binding.owner ||
		binding.executor != s.identity.ServerID {
		return nil, errStandaloneAuthority
	}
	return authority.OpenV06Rights(s.cfg.IdentityDir, originalenvelope.Anchor{
		Domain: binding.domain, Executor: binding.executor, Owner: originalenvelope.PublicKey(owner),
	}, true)
}
