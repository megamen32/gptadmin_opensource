package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	accessProfilesStateFilename = "access_profiles_state.json"
	accessProfileJSONMaxBytes   = 64 << 10
	accessProfileMaxListItems   = 256
	accessProfileMaxStringBytes = 256
	accessProfileStateMaxBytes  = 128 << 10
)

var (
	errAccessProfilesLockBusy = errors.New("access profiles file lock busy")
	accessProfilesProcessMu   sync.Mutex
)

// WorkspaceRef identifies an external workspace without copying its contents
// into Hub state.
type WorkspaceRef struct {
	MachineID       string `json:"machine_id"`
	WorkspacePath   string `json:"workspace_path"`
	StartupDocument string `json:"startup_document"`
	ShellTarget     string `json:"shell_target"`
}

// AccessProfile is the durable authorization profile associated with a
// managed MCP client. Policy evaluation is intentionally implemented by the
// later policy worker; this type only carries its stable inputs.
type AccessProfile struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	InstructionSetID string              `json:"instruction_set_id"`
	AccessMode       string              `json:"access_mode"`
	ApprovalMode     string              `json:"approval_mode"`
	AllowedTargets   []string            `json:"allowed_targets"`
	TargetIdentities map[string]string   `json:"target_identities,omitempty"`
	ApprovedFleet    bool                `json:"approved_fleet,omitempty"`
	TargetGroup      *accessTargetGroup  `json:"target_group,omitempty"`
	AllowedTools     []string            `json:"allowed_tools"`
	RootTools        *[]string           `json:"root_tools,omitempty"`
	ToolRules        []AccessToolRule    `json:"tool_rules,omitempty"`
	ReadRoots        *[]string           `json:"read_roots,omitempty"`
	WriteRoots       *[]string           `json:"write_roots,omitempty"`
	TargetFolders    map[string][]string `json:"target_folders,omitempty"`
	// DeniedTools are exact "target/tool" pairs a machine of a rights tree
	// does not get although the profile allows the tool everywhere (the
	// rule for new machines). A denial always wins over an allowance.
	DeniedTools     []string `json:"denied_tools,omitempty"`
	InspectAllFiles bool     `json:"inspect_all_files,omitempty"`
	secretSet       string
	WorkspaceRefs   []WorkspaceRef `json:"workspace_refs"`
	Version         int64          `json:"version"`
	UpdatedAt       time.Time      `json:"updated_at"`
}

// AccessToolRule narrows one exact target/tool pair already allowed by the profile.
type AccessToolRule struct {
	Target   string   `json:"target"`
	Tool     string   `json:"tool"`
	Actions  []string `json:"actions,omitempty"`
	ReadOnly bool     `json:"read_only,omitempty"`
}

type accessProfilesState struct {
	Profiles map[string]AccessProfile `json:"profiles"`
}

type accessProfileRequest struct {
	ID               string           `json:"id"`
	Name             string           `json:"name"`
	InstructionSetID string           `json:"instruction_set_id"`
	AccessMode       string           `json:"access_mode"`
	ApprovalMode     string           `json:"approval_mode"`
	AllowedTargets   []string         `json:"allowed_targets"`
	AllowedTools     []string         `json:"allowed_tools"`
	RootTools        json.RawMessage  `json:"root_tools"`
	ToolRules        []AccessToolRule `json:"tool_rules,omitempty"`
	ReadRoots        *[]string        `json:"read_roots,omitempty"`
	WriteRoots       *[]string        `json:"write_roots,omitempty"`
	InspectAllFiles  *bool            `json:"inspect_all_files,omitempty"`
	WorkspaceRefs    []WorkspaceRef   `json:"workspace_refs"`
}

type clientBindingRequest struct {
	ProfileID string `json:"profile_id"`
}

type accessProfileContextKey struct{}

// AccessProfileFromRequest returns the profile snapshot attached during JWT
// authentication. The copy prevents a policy worker from mutating request
// state shared with another consumer.
func AccessProfileFromRequest(r *http.Request) (AccessProfile, bool) {
	if r == nil {
		return AccessProfile{}, false
	}
	profile, ok := r.Context().Value(accessProfileContextKey{}).(AccessProfile)
	if !ok {
		return AccessProfile{}, false
	}
	return cloneAccessProfile(profile), true
}

// AccessProfileIDFromRequest returns the profile ID selected for this request,
// or an empty string when the managed token is not bound to a profile.
func AccessProfileIDFromRequest(r *http.Request) string {
	profile, ok := AccessProfileFromRequest(r)
	if !ok {
		return ""
	}
	return profile.ID
}

func cloneAccessProfile(profile AccessProfile) AccessProfile {
	if profile.TargetGroup != nil {
		group := *profile.TargetGroup
		group.Targets = slices.Clone(group.Targets)
		profile.TargetGroup = &group
	}
	if profile.TargetIdentities != nil {
		identities := make(map[string]string, len(profile.TargetIdentities))
		for target, identity := range profile.TargetIdentities {
			identities[target] = identity
		}
		profile.TargetIdentities = identities
	}
	profile.AllowedTargets = append([]string(nil), profile.AllowedTargets...)
	profile.AllowedTools = append([]string(nil), profile.AllowedTools...)
	profile.DeniedTools = append([]string(nil), profile.DeniedTools...)
	profile.RootTools = cloneStringSlicePointer(profile.RootTools)
	profile.WorkspaceRefs = append([]WorkspaceRef(nil), profile.WorkspaceRefs...)
	profile.ToolRules = append([]AccessToolRule(nil), profile.ToolRules...)
	profile.ReadRoots = cloneStringSlicePointer(profile.ReadRoots)
	profile.WriteRoots = cloneStringSlicePointer(profile.WriteRoots)
	if profile.TargetFolders != nil {
		folders := make(map[string][]string, len(profile.TargetFolders))
		for identity, roots := range profile.TargetFolders {
			folders[identity] = slices.Clone(roots)
		}
		profile.TargetFolders = folders
	}
	for i := range profile.ToolRules {
		profile.ToolRules[i].Actions = append([]string(nil), profile.ToolRules[i].Actions...)
	}
	return profile
}

func cloneStringSlicePointer(values *[]string) *[]string {
	if values == nil {
		return nil
	}
	cloned := append([]string{}, (*values)...)
	return &cloned
}

func filesystemACLActive(profile AccessProfile) bool {
	return profile.ReadRoots != nil || profile.WriteRoots != nil || len(profile.TargetFolders) != 0
}

func normalizeAccessToolRules(rules []AccessToolRule) ([]AccessToolRule, error) {
	if len(rules) > accessProfileMaxListItems {
		return nil, errors.New("tool_rules has too many entries")
	}
	out := make([]AccessToolRule, len(rules))
	seen := map[string]bool{}
	for i, rule := range rules {
		target, err := normalizeAccessProfileString(rule.Target, "tool_rules.target", true)
		if err != nil {
			return nil, err
		}
		tool, err := normalizeAccessProfileString(rule.Tool, "tool_rules.tool", true)
		if err != nil {
			return nil, err
		}
		if rule.ReadOnly && (target == "*" || tool == "*") {
			return nil, errors.New("read_only tool rules require an exact target and tool")
		}
		key := target + "\x00" + tool
		if seen[key] {
			return nil, errors.New("tool_rules contain a duplicate target/tool pair")
		}
		seen[key] = true
		actions, err := normalizeAccessProfileList(rule.Actions, "tool_rules.actions")
		if err != nil {
			return nil, err
		}
		normalized := AccessToolRule{Target: target, Tool: tool, Actions: actions, ReadOnly: rule.ReadOnly}
		// A rule may narrow a known write down to one of its read actions, but
		// it may never certify a known write as read-only. The classification
		// tables live in access_policy.go and are the single source of truth.
		if ruleDeclaresKnownWrite(normalized) {
			return nil, fmt.Errorf("tool_rules rule for %q/%q cannot be read_only: %s", target, tool, ruleWriteRefusal(normalized))
		}
		out[i] = normalized
	}
	return out, nil
}

func requestWithAccessProfile(r *http.Request, profile AccessProfile) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), accessProfileContextKey{}, cloneAccessProfile(profile)))
}

func (s *Server) accessProfilesStatePath() string {
	if s.cfg.ConfigDir == "" {
		return ""
	}
	return filepath.Join(s.authStoreDir(), accessProfilesStateFilename)
}

func readAccessProfilesState(statePath string) (map[string]AccessProfile, error) {
	profiles := map[string]AccessProfile{}
	if statePath == "" {
		return profiles, nil
	}
	b, err := os.ReadFile(statePath)
	if errors.Is(err, os.ErrNotExist) {
		return profiles, nil
	}
	if err != nil {
		return nil, err
	}
	if len(b) > accessProfileStateMaxBytes {
		return nil, fmt.Errorf("access profile state exceeds %d bytes", accessProfileStateMaxBytes)
	}
	var state accessProfilesState
	if err := json.Unmarshal(b, &state); err != nil {
		return nil, err
	}
	for id, profile := range state.Profiles {
		if id == "" || profile.ID != id || profile.Version < 1 {
			return nil, fmt.Errorf("invalid access profile %q in state", id)
		}
		normalized, err := normalizeAccessProfile(profile)
		if err != nil {
			return nil, fmt.Errorf("invalid access profile %q in state: %w", id, err)
		}
		profiles[id] = cloneAccessProfile(normalized)
	}
	return profiles, nil
}

func cloneAccessProfiles(profiles map[string]AccessProfile) map[string]AccessProfile {
	cloned := make(map[string]AccessProfile, len(profiles))
	for id, profile := range profiles {
		cloned[id] = cloneAccessProfile(profile)
	}
	return cloned
}

// missingInstructionProfilesLocked lists the loaded profiles whose instruction
// set is not provisioned on this node. A policy record replicates to every
// node while its instruction set is local, so such a profile keeps its
// restrictions and withholds only its instruction context.
func (s *Server) publishMissingInstructionProfilesLocked() []string {
	var missing []string
	for id, profile := range s.accessProfiles {
		if !s.instructionSetExists(profile.InstructionSetID) {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	s.danglingAccessProfiles.Store(&missing)
	return missing
}

func (s *Server) loadAccessProfilesState() error {
	profiles, err := s.readControlProfiles(s.accessProfilesStatePath())
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.accessProfiles = profiles
	missing := s.publishMissingInstructionProfilesLocked()
	s.mu.Unlock()
	for _, id := range missing {
		log.Printf("access profile %q references an instruction set missing on this node; requests bound to it fail closed", id)
	}
	return nil
}

func acquireAccessProfilesFileLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	lock, err := AcquireUpdateLock(path + ".lock")
	if err != nil {
		if isInstructionLockBusy(err) {
			return nil, fmt.Errorf("%w: %v", errAccessProfilesLockBusy, err)
		}
		return nil, err
	}
	return lock, nil
}

func writeAccessProfilesStateAtomic(filename string, data []byte) error {
	if len(data) > accessProfileStateMaxBytes {
		return fmt.Errorf("access profile state exceeds %d bytes", accessProfileStateMaxBytes)
	}
	if err := os.MkdirAll(filepath.Dir(filename), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(filename), ".access-profiles-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := replaceInstructionFile(tmpName, filename); err != nil {
		return err
	}
	return syncInstructionDirectory(filepath.Dir(filename))
}

func saveAccessProfilesState(path string, profiles map[string]AccessProfile) error {
	state := accessProfilesState{Profiles: cloneAccessProfiles(profiles)}
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return writeAccessProfilesStateAtomic(path, append(b, '\n'))
}

func (s *Server) accessProfilesSnapshot() (map[string]AccessProfile, error) {
	accessProfilesProcessMu.Lock()
	defer accessProfilesProcessMu.Unlock()
	path := s.accessProfilesStatePath()
	if path == "" {
		s.mu.Lock()
		profiles := cloneAccessProfiles(s.accessProfiles)
		s.mu.Unlock()
		return profiles, nil
	}
	lock, err := acquireAccessProfilesFileLock(path)
	if err != nil {
		return nil, err
	}
	profiles, readErr := s.readControlProfiles(path)
	releaseErr := ReleaseUpdateLock(lock)
	if readErr != nil {
		return nil, readErr
	}
	if releaseErr != nil {
		return nil, releaseErr
	}
	s.mu.Lock()
	s.accessProfiles = profiles
	s.publishMissingInstructionProfilesLocked()
	s.mu.Unlock()
	return cloneAccessProfiles(profiles), nil
}

func (s *Server) updateAccessProfiles(mutator func(map[string]AccessProfile) error) (map[string]AccessProfile, error) {
	s.mu.Lock()
	writeErr := s.authWriteErrorLocked()
	s.mu.Unlock()
	if writeErr != nil {
		return nil, writeErr
	}
	accessProfilesProcessMu.Lock()
	defer accessProfilesProcessMu.Unlock()
	path := s.accessProfilesStatePath()
	if path == "" {
		s.mu.Lock()
		profiles := cloneAccessProfiles(s.accessProfiles)
		s.mu.Unlock()
		if err := mutator(profiles); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.accessProfiles = cloneAccessProfiles(profiles)
		s.mu.Unlock()
		return profiles, nil
	}
	lock, err := acquireAccessProfilesFileLock(path)
	if err != nil {
		return nil, err
	}
	profiles, err := s.readControlProfiles(path)
	if err != nil {
		_ = ReleaseUpdateLock(lock)
		return nil, err
	}
	var before map[string]AccessProfile
	if s.ordered != nil {
		before = cloneAccessProfiles(profiles)
	}
	if err := mutator(profiles); err != nil {
		_ = ReleaseUpdateLock(lock)
		return nil, err
	}
	if s.ordered != nil {
		if err := writeOrderedChanges(s.ordered, "policy", before, profiles); err != nil {
			_ = ReleaseUpdateLock(lock)
			return nil, err
		}
	}
	// Serialize the complete authority image with token/client writes. Quorum
	// must commit this profile change before the local file is acknowledged.
	s.mu.Lock()
	if err := s.authWriteErrorLocked(); err != nil {
		s.mu.Unlock()
		_ = ReleaseUpdateLock(lock)
		return nil, err
	}
	candidate := accessProfilesState{Profiles: cloneAccessProfiles(profiles)}
	rollback, err := s.quorumPrepareAuthMutationLocked(nil, nil, &candidate)
	if err != nil {
		s.mu.Unlock()
		_ = ReleaseUpdateLock(lock)
		return nil, err
	}
	if err = saveAccessProfilesState(path, profiles); err != nil {
		s.quorumRollbackAuthMutationLocked(rollback)
		s.mu.Unlock()
		_ = ReleaseUpdateLock(lock)
		return nil, err
	}
	s.accessProfiles = cloneAccessProfiles(profiles)
	if s.authContinuityEnabled() {
		s.authState.ProfilesPresent = true
		if err := writeAccessStateJSON(s.authStatePath(), s.authState, 4096); err != nil {
			s.authState.Pending = true
			s.quorumAuthorityActiveWriter.Store(false)
			s.mu.Unlock()
			_ = ReleaseUpdateLock(lock)
			return nil, err
		}
	}
	s.mu.Unlock()
	if err := ReleaseUpdateLock(lock); err != nil {
		return nil, err
	}
	return profiles, nil
}

func accessProfileETag(version int64) string {
	return fmt.Sprintf(`"%d"`, version)
}

func readBoundedJSON(r *http.Request, dst any) error {
	body, err := io.ReadAll(http.MaxBytesReader(nilWriter{}, r.Body, accessProfileJSONMaxBytes))
	if err != nil {
		return err
	}
	if !utf8.Valid(body) {
		return errors.New("request body must be valid UTF-8")
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return errors.New("empty JSON body")
	}
	return json.Unmarshal(body, dst)
}

func normalizeAccessProfileList(values []string, field string) ([]string, error) {
	if len(values) > accessProfileMaxListItems {
		return nil, fmt.Errorf("%s has too many entries", field)
	}
	result := make([]string, len(values))
	for i, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, fmt.Errorf("%s must not contain empty entries", field)
		}
		if len([]byte(value)) > accessProfileMaxStringBytes {
			return nil, fmt.Errorf("%s entry exceeds %d bytes", field, accessProfileMaxStringBytes)
		}
		result[i] = value
	}
	return result, nil
}

// rootToolSelected checks presentation only; authorization remains separate.
func rootToolSelected(profile AccessProfile, target, tool string) bool {
	if profile.RootTools == nil {
		return false
	}
	return slices.Contains(*profile.RootTools, target+"/"+tool) || slices.Contains(*profile.RootTools, target+"/*")
}

func normalizeRootTools(roots *[]string) (*[]string, error) {
	if roots == nil {
		return nil, nil
	}
	values, err := normalizeAccessProfileList(*roots, "root_tools")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	validPart := func(s string) bool {
		if s == "" {
			return false
		}
		for _, c := range s {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
				return false
			}
		}
		return true
	}
	for _, entry := range values {
		parts := strings.Split(entry, "/")
		if len(parts) != 2 || !(parts[1] == "*" || validPart(parts[1])) {
			return nil, errors.New("root_tools must contain canonical target/tool or target/* entries")
		}
		target := strings.Split(parts[0], ":")
		valid := len(target) == 1 && target[0] == "hub" || len(target) == 2 && (target[0] == "shell" || target[0] == "file" || target[0] == "control") && validPart(target[1]) || len(target) == 4 && target[0] == "mcp" && target[1] == "shell" && validPart(target[2]) && validPart(target[3])
		if !valid || seen[entry] {
			return nil, errors.New("root_tools contains invalid or duplicate canonical entry")
		}
		seen[entry] = true
	}
	return &values, nil
}

func normalizeAccessProfileString(value, field string, required bool) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		if required {
			return "", fmt.Errorf("%s must not be empty", field)
		}
		return "", nil
	}
	if !utf8.ValidString(value) || len([]byte(value)) > accessProfileMaxStringBytes {
		return "", fmt.Errorf("%s must be valid and bounded", field)
	}
	return value, nil
}

func normalizeWorkspaceRefs(refs []WorkspaceRef) ([]WorkspaceRef, error) {
	if len(refs) > accessProfileMaxListItems {
		return nil, errors.New("workspace_refs has too many entries")
	}
	normalized := make([]WorkspaceRef, len(refs))
	for i, ref := range refs {
		machineID, err := normalizeAccessProfileString(ref.MachineID, "workspace_refs.machine_id", true)
		if err != nil {
			return nil, err
		}
		workspacePath, err := normalizeAccessProfileString(ref.WorkspacePath, "workspace_refs.workspace_path", true)
		if err != nil {
			return nil, err
		}
		startupDocument, err := normalizeAccessProfileString(ref.StartupDocument, "workspace_refs.startup_document", false)
		if err != nil {
			return nil, err
		}
		if startupDocument == "" {
			startupDocument = "AGENTS.md"
		}
		shellTarget, err := normalizeAccessProfileString(ref.ShellTarget, "workspace_refs.shell_target", true)
		if err != nil {
			return nil, err
		}
		normalized[i] = WorkspaceRef{MachineID: machineID, WorkspacePath: workspacePath, StartupDocument: startupDocument, ShellTarget: shellTarget}
	}
	return normalized, nil
}

func normalizeAccessProfile(profile AccessProfile) (AccessProfile, error) {
	// New machines always use the server file rules: a fleet-wide profile may
	// carry global roots only when they are empty. Folders of single machines
	// (TargetFolders) limit those machines only.
	if profile.ApprovedFleet && ((profile.ReadRoots != nil && len(*profile.ReadRoots) != 0) ||
		(profile.WriteRoots != nil && len(*profile.WriteRoots) != 0) || containsString(profile.AllowedTargets, "*")) {
		return AccessProfile{}, errors.New("approved fleet access requires server file rules and no wildcard targets")
	}
	id, err := normalizeAccessProfileString(profile.ID, "id", true)
	if err != nil {
		return AccessProfile{}, err
	}
	name, err := normalizeAccessProfileString(profile.Name, "name", false)
	if err != nil {
		return AccessProfile{}, err
	}
	if name == "" {
		name = id
	}
	instructionSetID, err := normalizeAccessProfileString(profile.InstructionSetID, "instruction_set_id", false)
	if err != nil {
		return AccessProfile{}, err
	}
	if instructionSetID == "" {
		instructionSetID = defaultInstructionSetID
	}
	if profile.AccessMode != accessModeFull && profile.AccessMode != accessModeReadonly {
		return AccessProfile{}, errors.New("access_mode must be full or readonly")
	}
	approvalMode := strings.ToLower(strings.TrimSpace(profile.ApprovalMode))
	if approvalMode == "" {
		approvalMode = approvalModeBoundedAutonomous
	}
	if profile.AccessMode == accessModeReadonly {
		approvalMode = approvalModeReadOnly
	}
	if approvalMode != approvalModeReadOnly && approvalMode != approvalModeAskBeforeWrite && approvalMode != approvalModeBoundedAutonomous && approvalMode != approvalModeUnrestricted {
		return AccessProfile{}, errors.New("approval_mode must be unrestricted, read_only, ask_before_write or bounded_autonomous")
	}
	if profile.InspectAllFiles && (profile.AccessMode != accessModeFull || approvalMode == approvalModeReadOnly || filesystemACLActive(profile)) {
		return AccessProfile{}, errors.New("inspect_all_files requires an effective full profile without read_roots or write_roots")
	}
	if profile.Version < 1 {
		return AccessProfile{}, errors.New("version must be positive")
	}
	allowedTargets, err := normalizeAccessProfileList(profile.AllowedTargets, "allowed_targets")
	if err != nil {
		return AccessProfile{}, err
	}
	allowedTools, err := normalizeAccessProfileList(profile.AllowedTools, "allowed_tools")
	if err != nil {
		return AccessProfile{}, err
	}
	toolRules, err := normalizeAccessToolRules(profile.ToolRules)
	if err != nil {
		return AccessProfile{}, err
	}
	deniedTools, err := normalizeDeniedTools(profile.DeniedTools)
	if err != nil {
		return AccessProfile{}, err
	}
	rootTools, err := normalizeRootTools(profile.RootTools)
	if err != nil {
		return AccessProfile{}, err
	}
	readRoots, err := normalizeFilesystemRoots(profile.ReadRoots, "read_roots")
	if err != nil {
		return AccessProfile{}, err
	}
	writeRoots, err := normalizeFilesystemRoots(profile.WriteRoots, "write_roots")
	if err != nil {
		return AccessProfile{}, err
	}
	if len(profile.TargetFolders) != 0 {
		// Empty global roots make the scoped grant fail closed on older Hubs.
		if readRoots == nil || len(*readRoots) != 0 || (writeRoots != nil && len(*writeRoots) != 0) || len(profile.TargetFolders) > accessProfileMaxListItems {
			return AccessProfile{}, errors.New("per-machine folders require empty global roots and bounded, pinned targets")
		}
		// Folders limit exactly the machines they are named for. The other
		// machines of the profile keep all their files and their commands
		// (a rights tree, 2026-12-12); every folder list still needs the
		// approved identity of an allowed machine target.
		folders := make(map[string][]string, len(profile.TargetFolders))
		for identity, roots := range profile.TargetFolders {
			pinned := slices.ContainsFunc(profile.AllowedTargets, func(target string) bool {
				return profile.TargetIdentities[target] == identity && (strings.HasPrefix(target, "shell:") || strings.HasPrefix(target, "file:"))
			})
			if !pinned {
				return AccessProfile{}, errors.New("per-machine folders need an approved identity for each target")
			}
			normalized, err := normalizeFilesystemRoots(&roots, "target_folders")
			if err != nil || len(*normalized) == 0 {
				return AccessProfile{}, errors.New("choose canonical absolute folder paths for every selected machine")
			}
			folders[identity] = *normalized
		}
		profile.TargetFolders = folders
	}
	workspaceRefs, err := normalizeWorkspaceRefs(profile.WorkspaceRefs)
	if err != nil {
		return AccessProfile{}, err
	}
	profile.ID = id
	profile.Name = name
	profile.InstructionSetID = instructionSetID
	profile.ApprovalMode = approvalMode
	profile.AllowedTargets = allowedTargets
	profile.AllowedTools = allowedTools
	profile.WorkspaceRefs = workspaceRefs
	profile.ToolRules = toolRules
	profile.RootTools = rootTools
	profile.ReadRoots = readRoots
	profile.WriteRoots = writeRoots
	profile.DeniedTools = deniedTools
	return profile, nil
}

// normalizeDeniedTools accepts exact "target/tool" pairs, sorted and unique.
func normalizeDeniedTools(entries []string) ([]string, error) {
	if len(entries) > accessProfileMaxListItems {
		return nil, errors.New("denied_tools has too many entries")
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		target, tool, found := strings.Cut(entry, "/")
		if !found || target == "" || tool == "" || strings.Contains(tool, "/") || target == "*" || tool == "*" ||
			strings.ContainsAny(entry, " \t\n") {
			return nil, errors.New("denied_tools entries must be exact target/tool pairs")
		}
		out = append(out, target+"/"+tool)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func normalizeFilesystemRoots(roots *[]string, field string) (*[]string, error) {
	if roots == nil {
		return nil, nil
	}
	if len(*roots) > accessProfileMaxListItems {
		return nil, fmt.Errorf("%s has too many entries", field)
	}
	if len(*roots) == 0 {
		empty := []string{}
		return &empty, nil
	}
	seen := map[string]bool{}
	out := make([]string, len(*roots))
	for i, root := range *roots {
		value, err := normalizeAccessProfileString(root, field, true)
		if err != nil {
			return nil, err
		}
		if seen[value] {
			return nil, fmt.Errorf("%s contains a duplicate root", field)
		}
		seen[value] = true
		out[i] = value
	}
	return &out, nil
}

func validateAccessProfile(profile AccessProfile) error {
	_, err := normalizeAccessProfile(profile)
	return err
}

func accessProfileIDFromPath(r *http.Request) (string, error) {
	raw := strings.TrimPrefix(r.URL.Path, "/admin/api/access-profiles/")
	if raw == "" || strings.Contains(raw, "/") {
		return "", errors.New("invalid access profile id")
	}
	id, err := url.PathUnescape(raw)
	if err != nil || strings.TrimSpace(id) == "" {
		return "", errors.New("invalid access profile id")
	}
	return strings.TrimSpace(id), nil
}

type accessProfileHTTPError struct {
	status int
	detail string
}

func (e *accessProfileHTTPError) Error() string { return e.detail }

func writeAccessProfileError(w http.ResponseWriter, err error) {
	var httpErr *accessProfileHTTPError
	if errors.As(err, &httpErr) {
		writeJSON(w, httpErr.status, map[string]any{"detail": httpErr.detail})
		return
	}
	if errors.Is(err, errAccessProfilesLockBusy) {
		writeJSON(w, http.StatusLocked, map[string]any{"detail": "access profiles are being updated"})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
}

func (s *Server) ownerMayGrantFullInspection(r *http.Request) bool {
	return s.authenticatedAdminCookie(r) || (s.cfg.CtlToken != "" && tokenMatches(r, s.cfg.CtlToken) && s.legacyCtlTokenAllowed())
}

func (s *Server) adminAccessProfiles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if r.URL.Query().Get("tool_tree") == "1" {
		if !s.ownerMayGrantFullInspection(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": "owner authentication required"})
			return
		}
		s.writeAccessToolTree(w, r)
		return
	}
	profiles, err := s.accessProfilesSnapshot()
	if err != nil {
		writeAccessProfileError(w, err)
		return
	}
	items := make([]AccessProfile, 0, len(profiles))
	for _, profile := range profiles {
		items = append(items, cloneAccessProfile(profile))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	writeJSON(w, http.StatusOK, map[string]any{"profiles": items})
}

func (s *Server) writeAccessToolTree(w http.ResponseWriter, r *http.Request) {
	const limit = 4096
	sources := []map[string]any{}
	count := 0
	truncated := false
	add := func(target, name, status, cacheStatus string, defs []map[string]any) {
		if len(sources) >= limit {
			truncated = true
			return
		}
		tools := []map[string]any{}
		seen := map[string]bool{}
		for _, tool := range toolsForRequest(r, target, defs) {
			name := firstString(tool, "name")
			if name == "" || seen[name] {
				continue
			}
			if count >= limit {
				truncated = true
				break
			}
			seen[name] = true
			tools = append(tools, map[string]any{"name": name})
			count++
		}
		sort.Slice(tools, func(i, j int) bool { return firstString(tools[i], "name") < firstString(tools[j], "name") })
		sources = append(sources, map[string]any{"target": target, "name": name, "status": status, "cache_status": cacheStatus, "tools": tools})
	}
	add("hub", "GPTAdmin Hub", "online", "built_in", hubTools())
	add("control:hub", "GPTAdmin Hub control", "online", "built_in", controlTools("control:hub"))
	cache := s.childSearchCache()
	s.mu.Lock()
	agents := s.publicAgentsLocked(r)
	s.mu.Unlock()
	sort.Slice(agents, func(i, j int) bool { return agents[i].AgentID < agents[j].AgentID })
	for _, agent := range agents {
		id := agent.AgentID
		if !profileAllowsTarget(r, id) || !agentOwnerConnectionAllowed(r, agent) {
			continue
		}
		status := "offline"
		if agent.Status == "online" {
			status = "online"
		}
		switch {
		case strings.HasPrefix(id, "shell:"):
			add(id, agent.Name, status, "built_in", shellTools())
		case strings.HasPrefix(id, "file:"):
			add(id, agent.Name, status, "built_in", fileToolsForAgent(agent))
		case strings.HasPrefix(id, "control:"):
			if id != "control:hub" {
				add(id, agent.Name, status, "built_in", controlTools(id))
			}
		case isChildMCPAgent(agent) && strings.HasPrefix(id, "mcp:shell:"):
			cacheStatus := "empty"
			cache.mu.Lock()
			for _, entry := range cache.entries {
				if entry.childID == id && entry.fingerprint != "" && !entry.loadedAt.IsZero() {
					cacheStatus = "last_known"
					break
				}
			}
			cache.mu.Unlock()
			add(id, agent.Name, status, cacheStatus, childSearchToolDefinitions(s, id))
		}
	}
	defaults := []string{"hub/discover", "hub/search", "hub/schema", "hub/exec", "hub/ro", "hub/job", "hub/expand", "hub/secret_request", "hub/file_share", "hub/fleet_transfer"}
	writeJSON(w, http.StatusOK, map[string]any{"sources": sources, "truncated": truncated, "root_tools_supported": true, "default_root_tools": defaults, "eligible_default_root_tools": []string{"hub/expose_service"}})
}

func (s *Server) adminAccessProfile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, err := accessProfileIDFromPath(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	switch r.Method {
	case http.MethodGet:
		profiles, err := s.accessProfilesSnapshot()
		if err != nil {
			writeAccessProfileError(w, err)
			return
		}
		profile, ok := profiles[id]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "access profile not found"})
			return
		}
		w.Header().Set("ETag", accessProfileETag(profile.Version))
		writeJSON(w, http.StatusOK, cloneAccessProfile(profile))
	case http.MethodPut:
		if strings.TrimSpace(r.Header.Get("If-Match")) == "" {
			writeJSON(w, http.StatusPreconditionRequired, map[string]any{"detail": "If-Match is required"})
			return
		}
		var req accessProfileRequest
		if err := readBoundedJSON(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
			return
		}
		if req.ID != "" && strings.TrimSpace(req.ID) != id {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "profile id does not match path"})
			return
		}
		inspectAllFiles := req.InspectAllFiles != nil && *req.InspectAllFiles
		var rootTools *[]string
		if len(req.RootTools) > 0 {
			if err := json.Unmarshal(req.RootTools, &rootTools); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "root_tools must be an array or null"})
				return
			}
		}
		owner := s.ownerMayGrantFullInspection(r)
		if inspectAllFiles && !owner {
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": "owner authentication is required to enable inspect_all_files"})
			return
		}
		candidate, err := normalizeAccessProfile(AccessProfile{
			ID:               id,
			Name:             req.Name,
			InstructionSetID: req.InstructionSetID,
			AccessMode:       strings.ToLower(strings.TrimSpace(req.AccessMode)),
			ApprovalMode:     strings.ToLower(strings.TrimSpace(req.ApprovalMode)),
			AllowedTargets:   req.AllowedTargets,
			AllowedTools:     req.AllowedTools,
			RootTools:        rootTools,
			ToolRules:        req.ToolRules,
			ReadRoots:        req.ReadRoots,
			WriteRoots:       req.WriteRoots,
			InspectAllFiles:  inspectAllFiles,
			WorkspaceRefs:    req.WorkspaceRefs,
			Version:          1,
			UpdatedAt:        time.Now().UTC(),
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
			return
		}
		if !s.instructionSetExists(candidate.InstructionSetID) {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "instruction set not found"})
			return
		}
		var saved AccessProfile
		_, err = s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
			current, exists := profiles[id]
			match := strings.TrimSpace(r.Header.Get("If-Match"))
			if match == "*" {
				if exists {
					return &accessProfileHTTPError{status: http.StatusPreconditionFailed, detail: "access profile already exists"}
				}
			} else if !exists {
				return &accessProfileHTTPError{status: http.StatusNotFound, detail: "access profile not found"}
			} else if match != accessProfileETag(current.Version) {
				return &accessProfileHTTPError{status: http.StatusPreconditionFailed, detail: "access profile version does not match"}
			}
			candidate.Version = 1
			if exists {
				if len(req.RootTools) == 0 {
					candidate.RootTools = cloneStringSlicePointer(current.RootTools)
				}
				if len(current.TargetFolders) != 0 {
					return &accessProfileHTTPError{http.StatusConflict, "per-machine OAuth folders cannot be replaced by a global profile edit"}
				}
				if len(current.DeniedTools) != 0 {
					return &accessProfileHTTPError{http.StatusConflict, "per-machine OAuth rules cannot be replaced by a global profile edit"}
				}
				if current.InspectAllFiles && !owner {
					return &accessProfileHTTPError{http.StatusForbidden, "owner authentication is required to change an inspect_all_files profile"}
				}
				if current.InspectAllFiles && req.InspectAllFiles == nil {
					candidate.InspectAllFiles = true
					if _, err := normalizeAccessProfile(candidate); err != nil {
						return &accessProfileHTTPError{http.StatusBadRequest, err.Error()}
					}
				}
				if current.TargetGroup != nil && !slices.Equal(candidate.AllowedTargets, current.AllowedTargets) {
					return &accessProfileHTTPError{http.StatusConflict, "targets of a grouped profile must be edited through its tree"}
				}
				candidate.TargetGroup = current.TargetGroup
				candidate.Version = current.Version + 1
			}
			candidate = s.pinAccessProfileTargets(candidate, current)
			profiles[id] = candidate
			saved = cloneAccessProfile(candidate)
			return nil
		})
		if err != nil {
			if _, ok := err.(*accessProfileHTTPError); ok {
				writeAccessProfileError(w, err)
				return
			}
			writeAccessProfileError(w, err)
			return
		}
		w.Header().Set("ETag", accessProfileETag(saved.Version))
		writeJSON(w, http.StatusOK, saved)
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
	}
}

func clientBindingIDFromPath(r *http.Request) (string, error) {
	raw := strings.TrimPrefix(r.URL.Path, "/admin/api/client-bindings/")
	if raw == "" || strings.Contains(raw, "/") {
		return "", errors.New("invalid managed token id")
	}
	id, err := url.PathUnescape(raw)
	if err != nil || strings.TrimSpace(id) == "" {
		return "", errors.New("invalid managed token id")
	}
	return strings.TrimSpace(id), nil
}

func (s *Server) adminClientBinding(w http.ResponseWriter, r *http.Request) {
	if err := s.refreshAccessState(); err != nil {
		writeJSON(w, 503, map[string]any{"detail": "access state unavailable"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPut && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "PUT, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	id, err := clientBindingIDFromPath(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	ownerCookie := s.ownerMayGrantFullInspection(r)
	ownerLocked := func() bool {
		if ownerCookie {
			return true
		}
		if requestAccessMode(r) == accessModeReadonly {
			return false
		}
		claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
		if record, ok := s.managedMCP[firstString(claims, "jti")]; ok {
			return record.Role == "owner" && record.RevokedAt == 0
		}
		client, ok := s.oauthClients[oauthConnectionID(claims)]
		return ok && client.Role == "owner" && !client.Revoked && !client.Onboarded
	}
	if r.Method == http.MethodDelete {
		if oauthOnboardedRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": "delegation cannot remove a connection's profile"})
			return
		}
		var req struct {
			BindingRevision *uint64 `json:"binding_revision"`
			Confirm         bool    `json:"confirm"`
		}
		if err := readBoundedJSON(r, &req); err != nil || req.BindingRevision == nil || !req.Confirm {
			writeJSON(w, http.StatusPreconditionRequired, map[string]any{"detail": "read the connection binding_revision from inventory, review removal, then retry with binding_revision and confirm=true"})
			return
		}
		s.mu.Lock()
		if !ownerLocked() {
			s.mu.Unlock()
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": "owner authentication is required to change a binding"})
			return
		}
		owner := s.bindingOwnerLocked(r, ownerCookie)
		record, managed := s.managedMCP[id]
		oauthClient, oauth := s.oauthClients[id]
		if managed && oauth {
			s.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "ambiguous connection identity"})
			return
		}
		if managed && record.ProfileID == "" {
			managed = false
		}
		if oauth && oauthClient.ProfileID == "" {
			oauth = false
		}
		if !managed && !oauth {
			s.mu.Unlock()
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "client binding not found"})
			return
		}
		if managed && (record.TokenKind == "oauth_refresh" || record.TokenKind == "legacy_ctl") {
			s.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "credential history and legacy control keys are not editable connections"})
			return
		}
		if (managed && record.BindingRevision != *req.BindingRevision) || (oauth && oauthClient.BindingRevision != *req.BindingRevision) {
			s.mu.Unlock()
			writeJSON(w, http.StatusPreconditionFailed, map[string]any{"detail": "connection changed; reload and review it again"})
			return
		}
		if (managed && (record.RevokedAt != 0 || record.Status == "revoked" || record.Status == "expired" || (record.ExpiresAt != 0 && record.ExpiresAt <= s.now().Unix()))) || (oauth && oauthClient.Revoked) {
			s.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "revoked or expired connection cannot be unbound"})
			return
		}
		var saveErr error
		if managed {
			if record.ProfileVersion != 0 {
				s.mu.Unlock()
				writeJSON(w, http.StatusConflict, map[string]any{"detail": "a delegated credential cannot be unbound"})
				return
			}
			record.ProfileID = ""
			record.SecretSet = "none"
			s.managedMCP[id] = record
			saveErr = s.withBindingOwnerFenceLocked(owner, "managed", func() error {
				return s.saveManagedMCPStateCheckedLocked(func(latest map[string]managedMCPToken) error {
					current, ok := latest[id]
					if !ok || current.BindingRevision != *req.BindingRevision || !s.validManagedBindingOwner(owner, latest) {
						return errAccessStateConflict
					}
					return nil
				})
			})
		} else {
			oauthClient.ProfileID = ""
			oauthClient.SecretSet = "none"
			s.oauthClients[id] = oauthClient
			saveErr = s.withBindingOwnerFenceLocked(owner, "oauth", func() error {
				return s.saveOAuthClientsStateCheckedLocked(func(latest map[string]oauthClientMetadata) error {
					current, ok := latest[id]
					if !ok || current.BindingRevision != *req.BindingRevision || !s.validOAuthBindingOwner(owner, latest) {
						return errAccessStateConflict
					}
					return nil
				})
			})
		}
		if saveErr != nil {
			if managed {
				s.managedMCP = cloneAccessRecords(s.managedMCPPersisted)
			} else {
				s.oauthClients = cloneAccessRecords(s.oauthClientsPersisted)
			}
			s.mu.Unlock()
			if errors.Is(saveErr, errAccessStateConflict) {
				writeJSON(w, http.StatusPreconditionFailed, map[string]any{"detail": "connection changed; reload and review it again"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": saveErr.Error()})
			return
		}
		s.mu.Unlock()
		response := map[string]any{"ok": true}
		if managed {
			response["token_id"] = id
		} else {
			response["client_id"] = id
		}
		writeJSON(w, http.StatusOK, response)
		return
	}
	var req struct {
		ProfileID       string  `json:"profile_id"`
		ProfileVersion  *int64  `json:"profile_version"`
		BindingRevision *uint64 `json:"binding_revision"`
		Confirm         bool    `json:"confirm"`
	}
	if err := readBoundedJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	profileID := strings.TrimSpace(req.ProfileID)
	if profileID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "profile_id is required"})
		return
	}
	if oauthOnboardedRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "owner confirmation is required to change a binding"})
		return
	}
	if req.ProfileVersion == nil || req.BindingRevision == nil || !req.Confirm {
		writeJSON(w, http.StatusPreconditionRequired, map[string]any{"detail": "read the connection binding_revision and target profile_version, review the profile, then retry with both and confirm=true"})
		return
	}
	accessProfilesProcessMu.Lock()
	defer accessProfilesProcessMu.Unlock()
	profilePath := s.accessProfilesStatePath()
	var profiles map[string]AccessProfile
	if profilePath != "" {
		lock, err := acquireAccessProfilesFileLock(profilePath)
		if err != nil {
			writeAccessProfileError(w, err)
			return
		}
		defer ReleaseUpdateLock(lock)
		profiles, err = s.readControlProfiles(profilePath)
		if err != nil {
			writeAccessProfileError(w, err)
			return
		}
	}
	s.mu.Lock()
	if !ownerLocked() {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "owner authentication is required to change a binding"})
		return
	}
	owner := s.bindingOwnerLocked(r, ownerCookie)
	if profiles != nil {
		s.accessProfiles = profiles
	}
	profile, ok := s.accessProfiles[profileID]
	if !ok {
		s.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "access profile not found"})
		return
	}
	if profile.InspectAllFiles && !s.ownerMayGrantFullInspection(r) {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "owner authentication is required to bind an inspect_all_files profile"})
		return
	}
	if profile.Version != *req.ProfileVersion {
		s.mu.Unlock()
		writeJSON(w, http.StatusPreconditionFailed, map[string]any{"detail": "profile changed; reload and review it again"})
		return
	}
	record, managed := s.managedMCP[id]
	oauthClient, oauth := s.oauthClients[id]
	if managed && oauth {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "ambiguous connection identity"})
		return
	}
	if !managed && !oauth {
		s.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "MCP token or OAuth client not found"})
		return
	}
	if managed && (record.TokenKind == "oauth_refresh" || record.TokenKind == "legacy_ctl") {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "credential history and legacy control keys are not editable connections"})
		return
	}
	if (managed && (record.RevokedAt != 0 || record.Status == "revoked" || record.Status == "expired" || (record.ExpiresAt != 0 && record.ExpiresAt <= s.now().Unix()))) || (oauth && oauthClient.Revoked) {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "revoked or expired connection cannot be rebound"})
		return
	}
	if (managed && record.BindingRevision != *req.BindingRevision) || (oauth && oauthClient.BindingRevision != *req.BindingRevision) {
		s.mu.Unlock()
		writeJSON(w, http.StatusPreconditionFailed, map[string]any{"detail": "connection changed; reload and review it again"})
		return
	}
	if (managed && record.ProfileID == profileID) || (oauth && oauthClient.ProfileID == profileID) {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "connection already has this profile"})
		return
	}
	var saveErr error
	if managed {
		if record.ProfileVersion != 0 && !record.matchesDelegatedRevision(s.accessProfiles[profileID]) {
			s.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "a delegated credential is pinned to its approved profile revision"})
			return
		}
		record.ProfileID = profileID
		s.managedMCP[id] = record
		saveErr = s.withBindingOwnerFenceLocked(owner, "managed", func() error {
			return s.saveManagedMCPStateCheckedLocked(func(latest map[string]managedMCPToken) error {
				current, ok := latest[id]
				if !ok || current.BindingRevision != *req.BindingRevision || !s.validManagedBindingOwner(owner, latest) {
					return errAccessStateConflict
				}
				return nil
			})
		})
	} else {
		oauthClient.ProfileID = profileID
		s.oauthClients[id] = oauthClient
		saveErr = s.withBindingOwnerFenceLocked(owner, "oauth", func() error {
			return s.saveOAuthClientsStateCheckedLocked(func(latest map[string]oauthClientMetadata) error {
				current, ok := latest[id]
				if !ok || current.BindingRevision != *req.BindingRevision || !s.validOAuthBindingOwner(owner, latest) {
					return errAccessStateConflict
				}
				return nil
			})
		})
	}
	if saveErr != nil {
		if managed {
			s.managedMCP = cloneAccessRecords(s.managedMCPPersisted)
		} else {
			s.oauthClients = cloneAccessRecords(s.oauthClientsPersisted)
		}
		s.mu.Unlock()
		if errors.Is(saveErr, errAccessStateConflict) {
			writeJSON(w, http.StatusPreconditionFailed, map[string]any{"detail": "connection changed; reload and review it again"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": saveErr.Error()})
		return
	}
	s.mu.Unlock()
	response := map[string]any{"profile_id": profileID}
	if managed {
		response["token_id"] = id
	} else {
		response["client_id"] = id
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) applyAccessProfileContext(r *http.Request, claims map[string]any) *http.Request {
	r = requestWithAccessStateFailure(r, nil)
	if err := s.refreshAccessState(); err != nil {
		return requestWithAccessStateFailure(r, err)
	}
	profile, profileID, bound := s.accessProfileBinding(claims)
	if !bound {
		if profileID != "" {
			return requestWithAccessProfile(r, AccessProfile{ID: profileID, AccessMode: accessModeReadonly, ApprovalMode: approvalModeReadOnly})
		}
		return r
	}
	claims["profile_id"] = profileID
	return requestWithAccessProfile(r, s.resolveAccessProfileTargets(profile))
}

func (s *Server) accessProfileBinding(claims map[string]any) (AccessProfile, string, bool) {
	jti := firstString(claims, "jti")
	clientID := oauthConnectionID(claims)
	s.mu.Lock()
	defer s.mu.Unlock()
	record, managed := s.managedMCP[jti]
	profileID := ""
	if managed {
		profileID = record.ProfileID
	}
	oauthClient, registered := s.oauthClients[clientID]
	if profileID == "" && clientID != "" {
		profileID = oauthClient.ProfileID
	}
	if profileID == "" && !managed && oauthClient.Onboarded {
		return AccessProfile{}, "missing-connection-profile", false
	}
	if profileID == "" && !managed && !registered {
		profileID = firstString(claims, "profile_id")
	}
	profile, bound := s.accessProfiles[profileID]
	// Override only the request copy, never the shared permission profile.
	if bound {
		set, instructions := oauthClient.SecretSet, oauthClient.InstructionOverride
		if managed {
			set, instructions = record.SecretSet, record.InstructionOverride
		}
		profile.secretSet = set
		if instructions != "" {
			profile.InstructionSetID = instructions
		}
	}
	if managed && record.ProfileVersion != 0 && !record.matchesDelegatedRevision(profile) {
		return AccessProfile{}, "unavailable-delegated-profile", false
	}
	return profile, profileID, bound
}

func (s *Server) readControlProfiles(path string) (map[string]AccessProfile, error) {
	profiles, err := readAccessProfilesState(path)
	if err == nil && s.ordered != nil {
		err = overlayOrdered(s.ordered, "policy", profiles)
	}
	return profiles, accessStateError("profiles", err)
}
