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

// filesystemACLPolicy travels only in a Hub-owned queue envelope, outside MCP
// tool arguments. The authenticated executor checks it against the job and
// asks the Hub to revalidate it immediately before running the callback.
type filesystemACLPolicy struct {
	FullClient       bool      `json:"full_client,omitempty"`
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
	if !filesystemACLActive(profile) {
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

func (s *Server) validateFilesystemACLJobLocked(job *shellJob, argsDigest string) error {
	policy := job.FilesystemACL
	if policy == nil || policy.Version != 1 || policy.JobID != job.ID || policy.Tool != job.ToolName ||
		policy.Target == "" || policy.ProfileID == "" || policy.ProfileVersion < 1 || policy.RootsDigest == "" ||
		policy.ArgumentsSHA256 != argsDigest {
		return errors.New("invalid filesystem ACL job binding")
	}
	policyServer, ok := filesystemACLTargetServer(policy.Target)
	if !ok || policyServer != canonicalShellQueueName(job.Server) {
		return errors.New("filesystem ACL target does not match executor")
	}
	profile, ok := s.accessProfiles[policy.ProfileID]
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
	profile, err := effectiveChildReadProfile(profile, policy.FullClient, policy.Target, job.ToolName, job.Arguments)
	if err != nil {
		return err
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
