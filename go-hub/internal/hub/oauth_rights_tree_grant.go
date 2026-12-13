package hub

import (
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

var errOAuthTreeDelegate = errors.New("choose an existing profile revision and the right to manage other connections")

// oauthTreeDelegation is pure: the management right of the tree with the
// profile the owner named, pinned to the revision the owner saw and checked
// again when the connection uses it.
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
	if !found || strconv.FormatInt(current.Version, 10) != version || !oauthOwnerDelegableProfile(current) {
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
// profile as a new independent profile, never replacing a shared profile.
func (s *Server) oauthTreeGrant(form url.Values, scope string) (*oauthOnboardingGrant, error) {
	if chosen := form.Get(oauthTreeSave); chosen != "" && chosen != oauthTreeSaveNew {
		return nil, errors.New("consent cannot modify a shared profile")
	}
	if form.Has(oauthTreeNew) && form.Get("future_machines_ack") != "on" {
		return nil, errors.New("confirm that the fleet grant includes newly approved machines")
	}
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
	if form.Has("rights_delegate_owner") {
		if !spec.Manage || !scopeCanExec(scope) || len(form[oauthTreeDelegate]) != 1 || len(form["rights_delegate_owner"]) != 1 || form.Get("rights_delegate_owner") != "on" {
			return nil, errOAuthTreeDelegate
		}
		if spec.DelegateProfile == oauthReconnectOwner {
			grant.Delegate = &oauthDelegation{OwnerConsent: profile.ID}
			return grant, nil
		}
	}
	if spec.Manage {
		if grant.Delegate = oauthTreeDelegation(profiles, spec.DelegateProfile); grant.Delegate == nil {
			return nil, errOAuthTreeDelegate
		}
		p := profiles[grant.Delegate.ProfileID]
		if p.AccessMode == accessModeFull && !scopeCanExec(scope) {
			return nil, errOAuthTreeDelegate
		}
		if form.Has("rights_delegate_owner") {
			if !oauthUnrestrictedOwnerProfile(p) {
				return nil, errOAuthTreeDelegate
			}
			grant.Delegate.OwnerConsent = profile.ID
		}
	} else if spec.DelegateProfile != "" {
		return nil, errOAuthTreeDelegate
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
