package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"
)

const fullInspectionACLVersion = 2

// filesystemACLPolicy travels only in a Hub-owned queue envelope, outside MCP
// tool arguments. The authenticated executor checks it against the job and
// asks the Hub to revalidate it immediately before running the callback.
type filesystemACLPolicy struct {
	FullClient       bool      `json:"full_client,omitempty"`
	ExecutorIdentity string    `json:"executor_identity,omitempty"`
	CredentialExpiry int64     `json:"credential_expiry,omitempty"`
	Version          int       `json:"version"`
	ProfileID        string    `json:"profile_id"`
	ProfileVersion   int64     `json:"profile_version"`
	RootsDigest      string    `json:"roots_digest"`
	JobID            string    `json:"job_id"`
	Target           string    `json:"target"`
	Tool             string    `json:"tool"`
	ArgumentsSHA256  string    `json:"args_sha256"`
	ReadRoots        *[]string `json:"read_roots,omitempty"`
	WriteRoots       *[]string `json:"write_roots,omitempty"`
}

func cloneFilesystemACLPolicy(policy *filesystemACLPolicy) *filesystemACLPolicy {
	if policy == nil {
		return nil
	}
	cloned := *policy
	cloned.ReadRoots = cloneStringSlicePointer(policy.ReadRoots)
	cloned.WriteRoots = cloneStringSlicePointer(policy.WriteRoots)
	return &cloned
}

func filesystemACLRootsDigest(profile AccessProfile) string {
	b, _ := json.Marshal(struct {
		ReadRoots  *[]string `json:"read_roots,omitempty"`
		WriteRoots *[]string `json:"write_roots,omitempty"`
	}{profile.ReadRoots, profile.WriteRoots})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// profileTargetFilesystemBound is pure: does the folder limit of the profile
// apply to this target? Global roots limit every target. Folders of single
// machines limit exactly the machines they are named for; the other machines
// of a rights tree keep all their files and their commands. A target the
// profile does not name stays bound, so an unknown machine never escapes.
func profileTargetFilesystemBound(profile AccessProfile, target string) bool {
	if !filesystemACLActive(profile) {
		return false
	}
	if len(profile.TargetFolders) == 0 || (profile.ReadRoots != nil && len(*profile.ReadRoots) != 0) ||
		(profile.WriteRoots != nil && len(*profile.WriteRoots) != 0) {
		return true
	}
	if len(profile.TargetFolders[profile.TargetIdentities[target]]) != 0 {
		return true
	}
	return !containsString(profile.AllowedTargets, target)
}

func profileWithTargetFolders(profile AccessProfile, identity string) (AccessProfile, error) {
	if len(profile.TargetFolders) == 0 {
		return profile, nil
	}
	roots := profile.TargetFolders[identity]
	if len(roots) == 0 {
		return AccessProfile{}, errors.New("no approved folders for this machine identity")
	}
	profile.ReadRoots = &roots
	if profile.WriteRoots != nil {
		profile.WriteRoots = &roots
	}
	return profile, nil
}

func filesystemACLArgumentsDigest(args map[string]any) (string, error) {
	b, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Apply an installation's explicit child read grant to a copy of the verified
// profile. Recompute it during executor revalidation so revocation is effective
// for queued calls. An existing scoped profile always keeps its own policy.
func effectiveChildReadProfile(profile AccessProfile, fullClient bool, target, tool string, args map[string]any) (AccessProfile, error) {
	if filesystemACLActive(profile) || profile.AccessMode != accessModeFull || tool != "mcp_call" || !filesystemACLSearchCall(target, args) {
		return profile, nil
	}
	raw := os.Getenv("GPTADMIN_GREPMESH_READ_GRANT")
	if raw == "" {
		return profile, nil
	}
	var grant struct {
		Profile string
		Target  string
		Roots   []string
	}
	if err := json.Unmarshal([]byte(raw), &grant); err != nil || grant.Profile == "" || !strings.HasPrefix(grant.Target, "shell:") || len(grant.Roots) == 0 {
		return profile, errors.New("invalid GPTADMIN_GREPMESH_READ_GRANT")
	}
	if (!fullClient && grant.Profile != profile.ID) || grant.Target != target {
		return profile, nil
	}
	for _, root := range grant.Roots {
		if !path.IsAbs(root) || path.Clean(root) != root {
			return profile, errors.New("invalid GrepMesh read grant directory")
		}
	}
	roots, err := normalizeFilesystemRoots(&grant.Roots, "GrepMesh grant roots")
	if err != nil {
		return profile, err
	}
	profile.ReadRoots = roots
	return profile, nil
}

// A full-shell client can already change every file in these roots. Refusing
// the same files through GrepMesh adds no security and breaks fleet search.
// Use the authenticated caller, never tool arguments, for an unbound grant.
func fullClientReadProfile(caller *taskCaller) AccessProfile {
	digest := sha256.Sum256([]byte(caller.ClientID + "\x00" + caller.TokenID + "\x00" + caller.Subject))
	return AccessProfile{ID: "full-client:" + hex.EncodeToString(digest[:]), Version: 1, AccessMode: accessModeFull}
}

func fullInspectionProfile(profile AccessProfile) AccessProfile {
	profile.ReadRoots = &[]string{"/"}
	return profile
}

// Resolve role from the live credential, never from a role supplied in claims.
func (s *Server) inspectionOwnerLocked(c *taskCaller, expiry, now int64) bool {
	if c == nil || c.ClientID == "" || expiry <= now {
		return false
	}
	if c.TokenID != "" {
		record, ok := s.managedMCP[c.TokenID]
		return ok && record.ClientID == c.ClientID && record.Role == "owner" && record.ProfileID == c.ProfileID &&
			record.AccessMode == accessModeFull && record.RevokedAt == 0 && (record.ExpiresAt == 0 || record.ExpiresAt > now)
	}
	client, ok := s.oauthClients[c.ClientID]
	return ok && client.Role == "owner" && !client.Revoked && !client.Onboarded && client.ProfileID == c.ProfileID
}

func (s *Server) toolFilesystemACL(r *http.Request, target, tool string, args map[string]any) (*filesystemACLPolicy, error) {
	policy, err := filesystemACLForToolRequest(r, target, tool, args)
	if err != nil || policy != nil || tool != "system_inspect" || requestAccessMode(r) != accessModeFull {
		return policy, err
	}
	profile, bound := AccessProfileFromRequest(r)
	if filesystemACLActive(profile) {
		return nil, nil
	}
	caller := taskCallerFromRequest(r)
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	s.mu.Lock()
	owner := s.inspectionOwnerLocked(caller, int64FromAnyValue(claims["exp"]), s.now().Unix())
	s.mu.Unlock()
	if !owner {
		return nil, nil
	}
	if !bound {
		profile = fullClientReadProfile(caller)
	}
	profile.InspectAllFiles = true
	return filesystemACLForToolRequest(requestWithAccessProfile(r, profile), target, tool, args)
}

func filesystemACLForToolRequest(r *http.Request, target, tool string, args map[string]any) (*filesystemACLPolicy, error) {
	if tool != "system_inspect" {
		return filesystemACLForRequest(r, target, tool, args)
	}
	profile, bound := AccessProfileFromRequest(r)
	_, executorTarget := filesystemACLTargetServer(target)
	if !bound || !profile.InspectAllFiles || !executorTarget || requestAccessMode(r) != accessModeFull {
		return filesystemACLForRequest(r, target, tool, args)
	}
	caller := taskCallerFromRequest(r)
	if caller == nil || caller.ClientID == "" {
		return nil, errors.New("full inspection requires an authenticated client binding")
	}
	policy, err := filesystemACLForRequest(requestWithAccessProfile(r, fullInspectionProfile(profile)), target, tool, args)
	if err != nil {
		return nil, err
	}
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	// An older executor refuses the new queue envelope even if its capability is stale.
	policy.Version = fullInspectionACLVersion
	policy.CredentialExpiry = int64FromAnyValue(claims["exp"])
	return policy, nil
}

func filesystemACLForRequest(r *http.Request, target, tool string, args map[string]any) (*filesystemACLPolicy, error) {
	profile, bound := AccessProfileFromRequest(r)
	var expiry int64
	fullClient := false
	if r != nil && tool == "mcp_call" && filesystemACLSearchCall(target, args) && !filesystemACLActive(profile) {
		caller := taskCallerFromRequest(r)
		fullClient = caller != nil && requestAccessMode(r) == accessModeFull && authorizeToolCall(r, target, "shell_exec") == nil
		if fullClient {
			claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
			expiry = int64FromAnyValue(claims["exp"])
			if !bound {
				profile = fullClientReadProfile(caller)
			}
		} else if bound && requestAccessMode(r) == accessModeReadonly {
			return nil, nil
		}
	}
	if !bound && !fullClient {
		return nil, nil
	}
	profile, err := effectiveChildReadProfile(profile, fullClient, target, tool, args)
	if err != nil {
		return nil, err
	}
	if !profileTargetFilesystemBound(profile, target) {
		return nil, nil
	}
	if tool == "mcp_call" {
		if !filesystemACLSearchCall(target, args) {
			return nil, errors.New("filesystem-bound profile permits only GrepMesh search/read_text")
		}
		if profile.ReadRoots == nil || len(*profile.ReadRoots) == 0 {
			return nil, errors.New("GrepMesh access requires non-empty read_roots")
		}
	} else if tool != "file_editor" && tool != "file_transfer" && tool != "system_inspect" {
		return nil, nil
	}
	profile, err = profileWithTargetFolders(profile, profile.TargetIdentities[target])
	if err != nil {
		return nil, err
	}
	digest, err := filesystemACLArgumentsDigest(args)
	if err != nil {
		return nil, fmt.Errorf("cannot bind filesystem ACL to arguments: %w", err)
	}
	return &filesystemACLPolicy{
		FullClient: fullClient, CredentialExpiry: expiry,
		Version: 1, ProfileID: profile.ID, ProfileVersion: profile.Version,
		RootsDigest: filesystemACLRootsDigest(profile), Target: target, Tool: tool,
		ArgumentsSHA256: digest, ReadRoots: cloneStringSlicePointer(profile.ReadRoots),
		WriteRoots: cloneStringSlicePointer(profile.WriteRoots),
	}, nil
}

func filesystemACLSearchCall(target string, args map[string]any) bool {
	ref := strings.ToLower(strings.TrimSpace(firstString(args, "ref")))
	name := strings.ToLower(strings.TrimSpace(firstString(args, "name")))
	host, shellTarget := strings.CutPrefix(target, "shell:")
	qualified := shellTarget && host != "" && strings.EqualFold(ref, host+"-GrepMesh")
	if (ref != "grepmesh" && !qualified) || (name != "search" && name != "search_text" && name != "read_text" && name != "find_paths") {
		return false
	}
	return true
}

func (s *Server) filesystemACLExecutorCapableLocked(server string) bool {
	agent := s.agents["shell:"+canonicalShellQueueName(server)]
	return agent != nil && intFromAny(agent.Meta["filesystem_acl_version"]) >= 1 && truthyAny(agent.Meta["approved"])
}

// Pin each opt-in request to the actual approved executor, even for wildcard profiles.
func (s *Server) inspectionExecutorIdentityLocked(server, target string) string {
	name := "shell:" + server
	agent := s.agents[name]
	if agent == nil || agent.Status == "awaiting_approval" || agent.Status == "disabled" || intFromAny(agent.Meta["filesystem_acl_version"]) < fullInspectionACLVersion {
		return ""
	}
	return approvedTargetIdentity(target, map[string]Agent{name: *agent})
}

// executorOwnsReceiptLocked already verified the credential. Do not extend
// this grant to legacy queues authenticated only by the fleet-wide shell key.
func (s *Server) inspectionExecutorCredentialBoundLocked(r *http.Request, server string) bool {
	target := "shell:" + server
	if r.Context().Value(memberExecutorKey{}) == target || r.Context().Value(attestedVoterKey{}) == target || s.localExecutorTokens[target] != "" {
		return true
	}
	agent := s.agents[target]
	return agent != nil && firstString(agent.Meta, shellTokenHashMetaKey) != ""
}

func (s *Server) validateFullInspectionLocked(job *shellJob, profile AccessProfile) error {
	policy := job.FilesystemACL
	if policy.Tool != "system_inspect" || profile.AccessMode != accessModeFull || profile.ApprovalMode == approvalModeReadOnly || filesystemACLActive(profile) {
		return errors.New("full inspection is no longer allowed by this profile")
	}
	if policy.ExecutorIdentity == "" || policy.ExecutorIdentity != s.inspectionExecutorIdentityLocked(job.Server, policy.Target) {
		return errors.New("full inspection executor approval, capability or identity changed")
	}
	caller, now := job.Caller, s.now().Unix()
	if !profile.InspectAllFiles {
		if !s.inspectionOwnerLocked(caller, policy.CredentialExpiry, now) || (caller.ProfileID != "" && (caller.ProfileID != profile.ID || caller.ProfileVersion != profile.Version)) {
			return errors.New("full inspection owner authority changed")
		}
		return nil
	}
	if caller == nil || caller.ClientID == "" || caller.ProfileID != profile.ID || caller.ProfileVersion != profile.Version ||
		(policy.CredentialExpiry != 0 && policy.CredentialExpiry <= now) {
		return errors.New("full inspection caller binding or expiry changed")
	}
	if caller.TokenID != "" {
		record, ok := s.managedMCP[caller.TokenID]
		if ok && record.ClientID == caller.ClientID && record.ProfileID == profile.ID && record.RevokedAt == 0 &&
			record.AccessMode == accessModeFull && (record.ExpiresAt == 0 || record.ExpiresAt > now) {
			return nil
		}
	} else if policy.CredentialExpiry > now && s.oauthClients[caller.ClientID].ProfileID == profile.ID {
		return nil
	}
	return errors.New("full inspection client is no longer eligible or bound")
}

func (s *Server) validateFilesystemACLJobLocked(job *shellJob, argsDigest string) error {
	policy := job.FilesystemACL
	if policy == nil || (policy.Version != 1 && policy.Version != fullInspectionACLVersion) || policy.JobID != job.ID || policy.Tool != job.ToolName ||
		policy.Target == "" || policy.ProfileID == "" || policy.ProfileVersion < 1 || policy.RootsDigest == "" ||
		policy.ArgumentsSHA256 != argsDigest {
		return errors.New("invalid filesystem ACL job binding")
	}
	policyServer, ok := filesystemACLTargetServer(policy.Target)
	if !ok || policyServer != canonicalShellQueueName(job.Server) {
		return errors.New("filesystem ACL target does not match executor")
	}
	profile, ok := s.accessProfiles[policy.ProfileID]
	if policy.Version == fullInspectionACLVersion && job.Caller != nil && job.Caller.ProfileID == "" {
		profile = fullClientReadProfile(job.Caller)
		ok = profile.ID == policy.ProfileID
	}
	if policy.FullClient {
		c := job.Caller
		if c == nil {
			return errors.New("GrepMesh read grant lost its authenticated caller")
		}
		now := s.now().Unix()
		record, managed := s.managedMCP[c.TokenID]
		credentialExpired := policy.CredentialExpiry > 0 && now >= policy.CredentialExpiry
		recordInactive := record.RevokedAt != 0 || record.AccessMode == accessModeReadonly || (record.ExpiresAt > 0 && now >= record.ExpiresAt)
		if credentialExpired || (managed && recordInactive) {
			return errors.New("GrepMesh caller credential expired, revoked, or downgraded")
		}
		binding := record.ProfileID
		if binding == "" {
			binding = s.oauthClients[c.ClientID].ProfileID
		}
		if binding != c.ProfileID {
			return errors.New("GrepMesh caller profile binding changed after enqueue")
		}
		if c.ProfileID == "" {
			profile = fullClientReadProfile(c)
			ok = true
		}
		if profile.ID != policy.ProfileID {
			return errors.New("GrepMesh read grant belongs to a different caller")
		}
	}
	if !ok || profile.Version != policy.ProfileVersion {
		return errors.New("filesystem ACL profile changed after enqueue")
	}
	if policy.Version == fullInspectionACLVersion {
		if err := s.validateFullInspectionLocked(job, profile); err != nil {
			return err
		}
		profile = fullInspectionProfile(profile)
	}
	profile, err := effectiveChildReadProfile(profile, policy.FullClient, policy.Target, job.ToolName, job.Arguments)
	if err != nil {
		return err
	}
	if len(profile.TargetFolders) != 0 {
		identity := approvedTargetIdentity(policy.Target, targetAgentMap(s.publicAgentsLocked(nil)))
		profile, err = profileWithTargetFolders(profile, identity)
		if err != nil {
			return err
		}
	}
	if !filesystemACLActive(profile) ||
		filesystemACLRootsDigest(profile) != policy.RootsDigest {
		return errors.New("filesystem ACL profile changed after enqueue")
	}
	if filesystemACLRootsDigest(AccessProfile{ReadRoots: policy.ReadRoots, WriteRoots: policy.WriteRoots}) != policy.RootsDigest {
		return errors.New("filesystem ACL roots do not match the bound profile")
	}
	return nil
}

func filesystemACLTargetServer(target string) (string, bool) {
	for _, prefix := range []string{"file:", "shell:"} {
		if strings.HasPrefix(target, prefix) {
			name := strings.TrimSpace(strings.TrimPrefix(target, prefix))
			if name == "" || strings.ContainsAny(name, "/\\") {
				return "", false
			}
			return canonicalShellQueueName(name), true
		}
	}
	return "", false
}
