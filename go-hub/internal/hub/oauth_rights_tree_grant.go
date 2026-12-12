package hub

import (
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

var errOAuthTreeDelegate = errors.New("choose an existing read-only profile of separate machines that this connection may apply, and the right to manage other connections")

// oauthTreeDelegation is pure: the management right of the tree with the
// profile the owner named, pinned to the revision the owner saw. Only an
// existing read-only profile of pinned machines can be delegated; it is
// checked again when the connection uses it.
func oauthTreeDelegation(profiles map[string]AccessProfile, picked string) *oauthDelegation {
	grant := &oauthDelegation{}
	if picked == "" {
		return grant
	}
	separator := strings.LastIndexByte(picked, ':')
	id, version := "", ""
	if separator > 0 {
		id, version = picked[:separator], picked[separator+1:]
	}
	current, found := profiles[id]
	if !found || strconv.FormatInt(current.Version, 10) != version || !oauthDelegableProfile(current) {
		return nil
	}
	grant.ProfileID, grant.ProfileVersion = id, current.Version
	return grant
}

// oauthProfileReplacement names the profile an owner chose to change instead
// of creating a new one, pinned to the revision the owner saw.
type oauthProfileReplacement struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
}

// oauthSpecNeedsWrite is pure: does any rule of the tree need the write scope?
func oauthSpecNeedsWrite(spec oauthRightsSpec) bool {
	if spec.Top.Commands || spec.Top.Files == oauthFilesEdit {
		return true
	}
	return slices.ContainsFunc(spec.Machines, func(grant oauthMachineGrant) bool {
		return grant.Rule.Commands || grant.Rule.Files == oauthFilesEdit
	})
}

// oauthTreeGrant is the adapter between the rights screen and the pure tree
// builder: it reads the fleet once, parses the posted tree, builds the
// profile and applies the owner's save choice (a new profile, or a change of
// the chosen one for every connection that uses it).
func (s *Server) oauthTreeGrant(form url.Values, scope string) (*oauthOnboardingGrant, error) {
	s.mu.Lock()
	agents := targetAgentMap(s.publicAgentsLocked(nil))
	profiles := cloneAccessProfiles(s.accessProfiles)
	s.mu.Unlock()
	spec, err := parseOAuthRightsTree(form, oauthTreeIdentities(agents))
	if err != nil {
		return nil, err
	}
	if oauthSpecNeedsWrite(spec) && !scopeCanExec(scope) {
		return nil, errors.New("this OAuth request does not permit commands or file editing")
	}
	spec.ID, spec.UpdatedAt = newID(), time.Now()
	spec.Name = form.Get("rights_name")
	if spec.Name == "" {
		spec.Name = "Права подключения"
	}
	profile, err := oauthRightsProfile(spec, agents)
	if err != nil {
		return nil, err
	}
	grant := &oauthOnboardingGrant{Profile: profile}
	if spec.Manage {
		if grant.Delegate = oauthTreeDelegation(profiles, spec.DelegateProfile); grant.Delegate == nil {
			return nil, errOAuthTreeDelegate
		}
	} else if spec.DelegateProfile != "" {
		return nil, errOAuthTreeDelegate
	}
	if chosen := form.Get(oauthTreeSave); chosen != "" && chosen != oauthTreeSaveNew {
		current, found := profiles[chosen]
		if !found || current.Version < 1 {
			return nil, errOAuthReconnectChanged
		}
		profile.ID, profile.Version = current.ID, current.Version+1
		grant.Profile = profile
		grant.Replace = &oauthProfileReplacement{ID: current.ID, Fingerprint: oauthReconnectFingerprint(current)}
	}
	return grant, nil
}

// storeOAuthGrantProfile writes the profile of a confirmed grant: a new one,
// or the chosen one replaced only when it still has the revision the owner saw.
func storeOAuthGrantProfile(s *Server, grant *oauthOnboardingGrant) error {
	p := grant.Profile
	_, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		if grant.Replace == nil {
			if _, exists := profiles[p.ID]; exists {
				return errOAuthReconnectChanged
			}
			profiles[p.ID] = p
			return nil
		}
		current, exists := profiles[grant.Replace.ID]
		if !exists || oauthReconnectFingerprint(current) != grant.Replace.Fingerprint || p.Version != current.Version+1 {
			return errOAuthReconnectChanged
		}
		profiles[p.ID] = p
		return nil
	})
	return err
}
