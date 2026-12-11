package server

import (
	"errors"
	"maps"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/oauth"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

type protectedMCPEnvironmentStore interface {
	StoreEnvironment(ref, binding string, values map[string]string) (string, error)
	Environment(id, ref, binding string) (map[string]string, error)
	RemoveEnvironment(id string) error
}
type protectedMCPEnvironmentIdentity struct{ Ref, Binding, CredentialID string }
type protectedMCPEnvironmentInput struct {
	Present bool
	Values  map[string]string
	Clear   bool
}
type protectedMCPEnvironmentOutcome struct {
	CredentialID                       string `json:"-"`
	HasProtectedEnvironment            bool   `json:"has_protected_env"`
	Committed, Changed, CleanupPending bool
}

// Omission retains a bound record. Only the explicit clear flag removes it;
// null, empty maps and caller-supplied opaque IDs are never accepted.
func parseProtectedMCPEnvironmentInput(config map[string]any) (protectedMCPEnvironmentInput, error) {
	var input protectedMCPEnvironmentInput
	if _, present := config["env_credential"]; present {
		return input, errors.New("protected MCP credential IDs cannot be supplied")
	}
	if raw, present := config["clear_protected_env"]; present {
		clear, ok := raw.(bool)
		if !ok {
			return input, errors.New("clear_protected_env must be a boolean")
		}
		input.Clear = clear
	}
	raw, present := config["protected_env"]
	input.Present = present
	if !present {
		return input, nil
	}
	if input.Clear {
		return input, errors.New("protected_env and clear_protected_env cannot be combined")
	}
	values := map[string]string{}
	switch entries := raw.(type) {
	case map[string]string:
		values = maps.Clone(entries)
	case map[string]any:
		for name, rawValue := range entries {
			value, ok := rawValue.(string)
			if !ok {
				return input, errors.New("protected environment values must be strings")
			}
			values[name] = value
		}
	default:
		return input, errors.New("protected_env must be a nonempty string map")
	}
	var err error
	input.Values, err = canonicalProtectedMCPEnvironment(values)
	return input, err
}
func canonicalProtectedMCPEnvironment(values map[string]string) (map[string]string, error) {
	if err := oauth.ValidateEnvironment(values); err != nil {
		return nil, err
	}
	return maps.Clone(values), nil
}

// The definition and credential are committed under mcpManageMu. Credentials
// are staged first, old sessions closed after publication, then old records
// retired. A lost revision removes only the newly staged record.
type protectedMCPEnvironmentPlan struct {
	OldID, NextID string
	Stage         bool
	Values        map[string]string
}

// The decision is independent of files, randomness and process lifecycle.
// A failed or missing prior read is represented by a nil stored map.
func planProtectedMCPEnvironmentUpdate(previous *protectedMCPEnvironmentIdentity, candidate protectedMCPEnvironmentIdentity, input protectedMCPEnvironmentInput, stored map[string]string) (protectedMCPEnvironmentPlan, error) {
	var plan protectedMCPEnvironmentPlan
	if candidate.Ref == "" || input.Present && input.Clear {
		return plan, errors.New("invalid protected MCP environment update")
	}
	if previous != nil {
		if previous.Ref != candidate.Ref {
			return plan, errors.New("protected MCP environment update must address the same configured ref")
		}
		plan.OldID = previous.CredentialID
	}
	if input.Clear {
		return plan, nil
	}
	if input.Present {
		if candidate.Binding == "" {
			return plan, errors.New("protected environment requires a bound stdio definition")
		}
		values, err := canonicalProtectedMCPEnvironment(input.Values)
		if err != nil {
			return plan, err
		}
		if previous != nil && plan.OldID != "" && previous.Binding == candidate.Binding && maps.Equal(stored, values) {
			plan.NextID = plan.OldID
			return plan, nil
		}
		plan.Stage = true
		plan.Values = values
		return plan, nil
	}
	if previous != nil && plan.OldID != "" {
		if previous.Binding != candidate.Binding {
			return plan, errors.New("retargeting protected MCP environment requires explicit replacement or removal")
		}
		plan.NextID = plan.OldID
	}
	return plan, nil
}

func applyProtectedMCPEnvironmentUpdate(store protectedMCPEnvironmentStore, previous *protectedMCPEnvironmentIdentity, candidate protectedMCPEnvironmentIdentity, input protectedMCPEnvironmentInput, commit func(string) (bool, error), closeSession func() error) (protectedMCPEnvironmentOutcome, error) {
	var outcome protectedMCPEnvironmentOutcome
	if previous != nil {
		outcome.CredentialID = previous.CredentialID
		outcome.HasProtectedEnvironment = previous.CredentialID != ""
	}
	if commit == nil || closeSession == nil || store == nil && (input.Present || outcome.CredentialID != "") {
		return outcome, errors.New("protected MCP environment update requires commit, close and a credential store")
	}
	var stored map[string]string
	if store != nil && previous != nil && previous.CredentialID != "" {
		stored, _ = store.Environment(previous.CredentialID, previous.Ref, previous.Binding)
	}
	plan, err := planProtectedMCPEnvironmentUpdate(previous, candidate, input, stored)
	if err != nil {
		return outcome, err
	}
	stagedID := ""
	if plan.Stage {
		stagedID, err = store.StoreEnvironment(candidate.Ref, candidate.Binding, plan.Values)
		if err != nil {
			return outcome, errors.New("could not stage protected MCP environment")
		}
		if stagedID == "" {
			return outcome, errors.New("protected MCP environment store returned an empty credential ID")
		}
		plan.NextID = stagedID
	}
	changed, err := commit(plan.NextID)
	if err != nil {
		if stagedID != "" && stagedID != plan.OldID {
			if cleanupErr := store.RemoveEnvironment(stagedID); cleanupErr != nil {
				outcome.CleanupPending = true
				return outcome, errors.Join(err, errors.New("could not remove staged MCP credential"))
			}
		}
		return outcome, err
	}
	outcome.CredentialID = plan.NextID
	outcome.HasProtectedEnvironment = plan.NextID != ""
	outcome.Committed = true
	outcome.Changed = changed
	if !changed {
		if stagedID != "" && stagedID != plan.OldID {
			outcome.CleanupPending = true
			return outcome, errors.New("MCP credential commit did not report its configuration change")
		}
		return outcome, nil
	}
	if err := closeSession(); err != nil {
		outcome.CleanupPending = true
		return outcome, errors.New("MCP configuration committed; child session close failed")
	}
	if plan.OldID != "" && plan.OldID != plan.NextID {
		if err := store.RemoveEnvironment(plan.OldID); err != nil {
			outcome.CleanupPending = true
			return outcome, errors.New("MCP configuration committed; old credential retirement failed")
		}
	}
	return outcome, nil
}

func (s *Server) mcpUpsertProtectedEnvironment(agent, previous supervisor.Agent, input protectedMCPEnvironmentInput, expectedRevision *string) (map[string]any, error) {
	binding, err := supervisor.ProtectedEnvironmentBinding(agent)
	if err != nil {
		return nil, err
	}
	if input.Present {
		if err := supervisor.ValidateProtectedEnvironment(agent, input.Values); err != nil {
			return nil, err
		}
	}
	if s.oauthManager == nil {
		return nil, errors.New("protected MCP environment store is unavailable")
	}
	var prior *protectedMCPEnvironmentIdentity
	if previous.Ref != "" {
		prior = &protectedMCPEnvironmentIdentity{Ref: previous.Ref, CredentialID: previous.EnvCredential}
		if previous.EnvCredential != "" {
			oldBinding, err := supervisor.ProtectedEnvironmentBinding(previous)
			if err != nil {
				return nil, err
			}
			prior.Binding = oldBinding
		}
	}
	var revision string
	outcome, updateErr := applyProtectedMCPEnvironmentUpdate(s.oauthManager, prior, protectedMCPEnvironmentIdentity{Ref: agent.Ref, Binding: binding}, input,
		func(id string) (bool, error) {
			agent.EnvCredential = id
			var changed bool
			var err error
			revision, changed, err = s.supervisor.UpsertWithRevision(agent, expectedRevision)
			return changed, err
		},
		func() error { return s.childMCP.Close(agent.Ref) })
	if updateErr != nil && !outcome.Committed {
		return nil, updateErr
	}
	saved := map[string]any{"action": "upsert", "ref": agent.Ref, "transport": agent.Transport, "enabled": agent.Enabled, "config_revision": revision, "unchanged": !outcome.Changed, "has_protected_env": outcome.HasProtectedEnvironment,
		"next_action": map[string]any{"tool": "mcp_tools", "ref": agent.Ref}}
	if updateErr != nil {
		saved["cleanup_pending"] = true
		saved["warning"] = "MCP definition saved; previous connection credential cleanup is incomplete"
	}
	return mcpText("MCP definition saved", saved), nil
}
