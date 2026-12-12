package hub

import (
	"errors"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

// The rights tree of one connection (agreed with the owner 2026-12-12):
// other connections, one rule for every machine, new machines on demand,
// and a separate rule for a single machine. Everything here is pure: the
// builder turns a tree into one ordinary access profile, and the existing
// gates enforce it.

const (
	oauthFilesNone = "none"
	oauthFilesRead = "read"
	oauthFilesEdit = "edit"
)

// oauthMachineRule is what may be done on one machine.
type oauthMachineRule struct {
	Commands bool
	Files    string   // none, read or edit
	Folders  []string // absolute folders; empty means all files
}

// oauthMachineGrant is one current machine with the rule that applies to it
// (the rule of the tree or its own).
type oauthMachineGrant struct {
	Identity string // the approved identity of the machine on every node
	Rule     oauthMachineRule
}

// oauthRightsSpec is the filled rights tree.
type oauthRightsSpec struct {
	Name        string
	Manage      bool // manage other connections and their rights
	Top         oauthMachineRule
	NewMachines bool // the rule also applies to machines approved later
	Machines    []oauthMachineGrant
	// DelegateProfile is the owner-approved profile within which a connection
	// that manages other connections may issue new ones ("<id>:<version>");
	// empty leaves it the right to see and revoke them.
	DelegateProfile string
	ID              string
	UpdatedAt       time.Time
}

var (
	oauthTreeFileTools = []string{"file_editor", "file_transfer", "system_inspect"}
	// oauthTreeReadActions are the proven read actions of the file tools;
	// the classification table readActionTools is their source of truth.
	oauthTreeReadActions = map[string][]string{
		"file_editor":    {"view"},
		"file_transfer":  {"download_begin", "download_chunk", "download_abort", "stat", "list"},
		"system_inspect": {"read_file", "list_directory"},
	}
	oauthTreeHubTools = []string{"ro", "discover", "schema", "job"}
)

// oauthRuleTools lists the tools a rule allows on a machine, in stable order.
func oauthRuleTools(rule oauthMachineRule) []string {
	var tools []string
	if rule.Commands {
		tools = append(tools, "shell_exec")
	}
	if rule.Files != oauthFilesNone {
		tools = append(tools, oauthTreeFileTools...)
	}
	return tools
}

// validateOAuthMachineRule refuses what the model cannot keep apart.
func validateOAuthMachineRule(rule oauthMachineRule) error {
	switch rule.Files {
	case oauthFilesNone, oauthFilesRead, oauthFilesEdit:
	default:
		return errors.New("unknown file access level")
	}
	if len(rule.Folders) != 0 && rule.Files == oauthFilesNone {
		return errors.New("folders need a file access level")
	}
	if rule.Commands && (rule.Files != oauthFilesEdit || len(rule.Folders) != 0) {
		// Commands run as the executor and read every file of the machine.
		return errors.New("commands need file editing and all files")
	}
	for _, folder := range rule.Folders {
		if !path.IsAbs(folder) || path.Clean(folder) != folder || folder == "/" {
			return errors.New("folders must be canonical absolute paths below the filesystem root")
		}
	}
	return nil
}

// oauthMachineTarget returns the shell target of a verified machine by its
// approved identity. A machine is addressed through its shell target for
// both its commands and its files; that is the canonical form the target
// resolver keeps.
func oauthMachineTarget(identity string, agents map[string]Agent) (string, error) {
	for _, target := range sortedOAuthKeys(agents) {
		if strings.HasPrefix(target, "shell:") && oauthMachineIdentity(target, agents) != "" && oauthMachineIdentity(target, agents) == identity {
			return target, nil
		}
	}
	return "", errors.New("a selected machine is no longer verified")
}

// oauthTreeIdentities lists the verified machines in the stable order of the
// rights screen: by name.
func oauthTreeIdentities(agents map[string]Agent) []string {
	var identities []string
	for _, target := range sortedOAuthKeys(agents) {
		if identity := oauthMachineIdentity(target, agents); identity != "" && !slices.Contains(identities, identity) {
			identities = append(identities, identity)
		}
	}
	return identities
}

// oauthRightsProfile is pure: it builds the access profile of a rights tree.
//
// Every allowance is written twice on purpose — as an allowed tool and as a
// tool rule — so the "rules only narrow" gate sees each machine as an exact
// allow list. With new machines the rule of the tree is granted globally
// and named by wildcard rules; a machine with less writes its missing tools
// into DeniedTools, a machine with more gets exact entries.
func oauthRightsProfile(spec oauthRightsSpec, agents map[string]Agent) (AccessProfile, error) {
	profile := AccessProfile{ID: "oauth-" + spec.ID, Name: spec.Name, Version: 1, UpdatedAt: spec.UpdatedAt.UTC(),
		ApprovalMode: approvalModeUnrestricted, AllowedTargets: []string{"hub"},
		AllowedTools: slices.Clone(oauthTreeHubTools), TargetIdentities: map[string]string{}}
	if spec.Name == "" {
		profile.Name = "Права подключения"
	}
	if err := validateOAuthMachineRule(spec.Top); err != nil {
		return AccessProfile{}, err
	}
	full := spec.Manage
	if spec.NewMachines {
		profile.ApprovedFleet = true
		full = full || spec.Top.Commands || spec.Top.Files == oauthFilesEdit
		for _, tool := range oauthRuleTools(spec.Top) {
			profile.AllowedTools = append(profile.AllowedTools, tool)
			profile.ToolRules = append(profile.ToolRules, oauthTreeRule("*", tool, spec.Top.Files))
		}
	}
	// allowedGlobally is the set of tools the rule of the tree grants to
	// every machine when new machines are included.
	allowedGlobally := map[string]bool{}
	for _, tool := range oauthRuleTools(spec.Top) {
		if spec.NewMachines {
			allowedGlobally[tool] = true
		}
	}
	foldersEdit := false
	for _, grant := range spec.Machines {
		if err := validateOAuthMachineRule(grant.Rule); err != nil {
			return AccessProfile{}, err
		}
		target, err := oauthMachineTarget(grant.Identity, agents)
		if err != nil {
			return AccessProfile{}, err
		}
		targets, identity := []string{target}, grant.Identity
		full = full || grant.Rule.Commands || grant.Rule.Files == oauthFilesEdit
		granted := oauthRuleTools(grant.Rule)
		for _, target := range targets {
			profile.AllowedTargets = append(profile.AllowedTargets, target)
			profile.TargetIdentities[target] = identity
			for _, tool := range slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(granted), oauthRuleTools(spec.Top)...)))) {
				if !slices.Contains(granted, tool) {
					// The machine has less than the rule of the tree.
					if allowedGlobally[tool] {
						profile.DeniedTools = append(profile.DeniedTools, target+"/"+tool)
					}
					continue
				}
				profile.ToolRules = append(profile.ToolRules, oauthTreeRule(target, tool, grant.Rule.Files))
				if !allowedGlobally[tool] {
					profile.AllowedTools = append(profile.AllowedTools, target+"/"+tool)
				}
			}
		}
		if len(grant.Rule.Folders) != 0 {
			if intFromAny(agents[target].Meta["filesystem_acl_version"]) < 1 {
				return AccessProfile{}, errors.New("a selected machine does not enforce folder limits")
			}
			if profile.TargetFolders == nil {
				profile.TargetFolders = map[string][]string{}
			}
			profile.TargetFolders[identity] = slices.Clone(grant.Rule.Folders)
			foldersEdit = foldersEdit || grant.Rule.Files == oauthFilesEdit
		}
	}
	if spec.Manage {
		profile.AllowedTools = append(profile.AllowedTools, "access_clients")
		profile.ToolRules = append(profile.ToolRules, AccessToolRule{Target: "hub", Tool: "access_clients"})
	}
	profile.AccessMode = accessModeReadonly
	if full {
		profile.AccessMode = accessModeFull
		// Commands, editing and the management of other connections are run
		// through the "exec" facade of the Hub; the rules above keep it to
		// exactly what the tree allows.
		profile.AllowedTools = append(profile.AllowedTools, "exec")
	}
	if len(profile.TargetFolders) != 0 {
		// Empty global roots: the folders of each machine are the roots.
		profile.ReadRoots = &[]string{}
		if foldersEdit {
			profile.WriteRoots = &[]string{}
		}
	}
	return normalizeAccessProfile(profile)
}

// oauthTreeRule names one tool of one target; a read-only rule lists the
// proven read actions so no write slips through.
func oauthTreeRule(target, tool, files string) AccessToolRule {
	rule := AccessToolRule{Target: target, Tool: tool}
	if files == oauthFilesRead {
		rule.Actions = slices.Clone(oauthTreeReadActions[tool])
	}
	return rule
}

// The field names of the rights tree on the rights screen.
const (
	oauthTreePrefix   = "rights_"
	oauthTreeManage   = "rights_manage"
	oauthTreeNew      = "rights_new_machines"
	oauthTreeSave     = "rights_save"
	oauthTreeSaveNew  = "new"
	oauthTreeDelegate = "rights_delegate"
)

// oauthTreeMachineFields are the field names of one machine of the tree.
type oauthTreeMachineFields struct{ Include, Own, Commands, Files, Where, Folders string }

func oauthTreeFields(identity string) oauthTreeMachineFields {
	return oauthTreeMachineFields{
		Include: "machine_" + identity, Own: "own_" + identity, Commands: "m_" + identity + "_commands",
		Files: "m_" + identity + "_files", Where: "m_" + identity + "_where", Folders: "m_" + identity + "_folders",
	}
}

// parseOAuthTreeRule is pure: one rule from its fields.
func parseOAuthTreeRule(form url.Values, commands, files, where, folders string) (oauthMachineRule, error) {
	var roots []string
	if form.Get(where) == "folders" && form.Get(files) != oauthFilesNone {
		for _, folder := range strings.Split(form.Get(folders), "\n") {
			if folder = strings.TrimSpace(folder); folder != "" {
				roots = append(roots, folder)
			}
		}
		if len(roots) == 0 {
			return oauthMachineRule{}, errors.New("enter at least one folder for a folder limit")
		}
	}
	return oauthMachineRule{Commands: form.Get(commands) == "on", Files: form.Get(files), Folders: roots}, nil
}

// parseOAuthRightsTree is pure: the rights tree the owner filled in. Every
// machine starts from the rule of the tree; a machine marked as separately
// configured reads its own fields. Identities come in the stable order of
// the rights screen.
func parseOAuthRightsTree(form url.Values, identities []string) (oauthRightsSpec, error) {
	// A checkbox without a value is submitted as an empty string.
	spec := oauthRightsSpec{Manage: form.Has(oauthTreeManage), NewMachines: form.Has(oauthTreeNew), DelegateProfile: form.Get(oauthTreeDelegate)}
	var err error
	if spec.Top, err = parseOAuthTreeRule(form, "rights_commands", "rights_files", "rights_where", "rights_folders"); err != nil {
		return oauthRightsSpec{}, err
	}
	if err := validateOAuthMachineRule(spec.Top); err != nil {
		return oauthRightsSpec{}, err
	}
	for _, identity := range identities {
		fields := oauthTreeFields(identity)
		if !form.Has(fields.Include) {
			continue
		}
		rule := spec.Top
		if form.Has(fields.Own) {
			if rule, err = parseOAuthTreeRule(form, fields.Commands, fields.Files, fields.Where, fields.Folders); err != nil {
				return oauthRightsSpec{}, err
			}
			if err := validateOAuthMachineRule(rule); err != nil {
				return oauthRightsSpec{}, err
			}
		}
		spec.Machines = append(spec.Machines, oauthMachineGrant{Identity: identity, Rule: rule})
	}
	if len(spec.Machines) == 0 && !spec.NewMachines {
		return oauthRightsSpec{}, errors.New("select at least one machine or the new machines")
	}
	return spec, nil
}
