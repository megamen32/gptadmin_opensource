package hub

import (
	"crypto/rand"
	"errors"
	"net/http"
	"strings"
)

const generatedSecretDefaultEnvName = "GPTADMIN_SECRET"

func failedSecretResult(err error) map[string]any {
	return map[string]any{"status": "failed", "error": err.Error()}
}

// generatedSecretAnswer describes the outcome without any value. When a
// current secret exists, both names are listed and the next step explains
// how to make the new one current.
func generatedSecretAnswer(outcome generatedOutcome) map[string]any {
	out := map[string]any{"status": "ready", "created": outcome.Created}
	if outcome.CurrentRef == "" {
		out["secret_ref"] = outcome.Ref
		out["name"] = outcome.Name
		out["use"] = secretUseHint(outcome.Ref)
		out["next_step"] = "Pass use where the value is needed; the hub fills it in and you never see it."
		return out
	}
	out["new"] = map[string]any{"secret_ref": outcome.Ref, "name": outcome.Name}
	out["current"] = map[string]any{"secret_ref": outcome.CurrentRef, "name": outcome.CurrentName}
	out["next_step"] = "Enter current and new on the site, sign in with the new one, then call secret_request({name:\"" +
		outcome.CurrentName + "\", promote:true})."
	return out
}

// generateSecretForOwner handles secret_request with generate. It never
// returns the generated value and never issues an input link.
func (s *Server) generateSecretForOwner(r *http.Request, owner string, args map[string]any, meta SecretRequestMeta, opts generateOptions) map[string]any {
	if err := generateArgsError(args, meta.Name, meta.Scope); err != nil {
		return failedSecretResult(err)
	}
	label := firstString(args, "label")
	if label == "" {
		label = meta.Name
	}
	scope := normalizeSecretScopes(meta.Scope)
	if label == "" && len(scope) > 0 {
		label = scope[0]
	}
	envName := firstString(args, "env_name")
	if envName == "" {
		envName = generatedSecretDefaultEnvName
	}
	outcome, err := s.secretStore.generateNamed(owner, secretOwners(r, owner), meta, label, envName, opts, rand.Reader)
	if err != nil {
		return failedSecretResult(err)
	}
	return generatedSecretAnswer(outcome)
}

// promoteSecretForOwner makes NAME.new current. Its only inputs are name and promote.
func (s *Server) promoteSecretForOwner(r *http.Request, owner string, args map[string]any, name string) map[string]any {
	for key := range args {
		if key != "name" && key != "promote" {
			return failedSecretResult(errors.New("promote accepts only name"))
		}
	}
	if promote, ok := args["promote"].(bool); !ok || !promote {
		return failedSecretResult(errors.New("promote must be true"))
	}
	if strings.TrimSpace(name) == "" {
		return failedSecretResult(errors.New("promote needs name"))
	}
	outcome, err := s.secretStore.promoteNamed(owner, secretOwners(r, owner), name)
	if err != nil {
		return failedSecretResult(err)
	}
	return map[string]any{
		"status":   "ready",
		"promoted": true,
		"current":  map[string]any{"secret_ref": outcome.Ref, "name": outcome.Name},
		"previous": map[string]any{"secret_ref": outcome.PreviousRef, "name": outcome.Name + previousSecretSuffix},
		"next_step": "The new value is now " + outcome.Name + ". The old one stays as " + outcome.Name + previousSecretSuffix +
			" for rollback.",
	}
}
