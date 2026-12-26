package hub

import (
	"crypto/rand"
	"errors"
	"net/http"
)

const generatedSecretDefaultEnvName = "GPTADMIN_SECRET"

func failedSecretResult(err error) map[string]any {
	return map[string]any{"status": "failed", "error": err.Error()}
}

// generatedSecretAnswer describes the outcome without any value. When a
// current secret exists, both names are listed and the next step explains
// how to make the new one current.
func generatedSecretAnswer(outcome generatedOutcome, visibleNames []string) map[string]any {
	out := map[string]any{"status": "ready", "created": outcome.Created}
	newMark := secretMarkFor(outcome.Ref, outcome.Name, visibleNames)
	if outcome.CurrentRef == "" {
		out["secret_ref"] = outcome.Ref
		out["name"] = outcome.Name
		out["use"] = secretUseHint(outcome.Ref)
		out["mark"] = newMark
		out["next_step"] = "Write " + newMark + " as is in a shell command or a password field. The real value is filled in; you never see it."
		return out
	}
	currentMark := secretMarkFor(outcome.CurrentRef, outcome.CurrentName, visibleNames)
	out["new"] = map[string]any{"secret_ref": outcome.Ref, "name": outcome.Name, "mark": newMark}
	out["current"] = map[string]any{"secret_ref": outcome.CurrentRef, "name": outcome.CurrentName, "mark": currentMark}
	out["next_step"] = "On the site enter " + currentMark + " as the current password and " + newMark + " as the new one. Sign in with " +
		newMark + ". Then call secret_request({\"name\":\"" + outcome.CurrentName + "\",\"promote\":true})."
	return out
}

// generateSecretForOwner handles secret_request with generate. It never
// returns the generated value and never issues an input link.
func (s *Server) generateSecretForOwner(r *http.Request, owner string, args map[string]any, meta SecretRequestMeta, opts generateOptions) map[string]any {
	if err := generateArgsError(args, meta.Name, meta.Scope); err != nil {
		return failedSecretResult(err)
	}
	requested := generateRequest{Name: meta.Name, Scope: meta.Scope, Account: meta.Account,
		Label: firstString(args, "label"), EnvName: firstString(args, "env_name")}
	key, err := parseGenerateKey(args["idempotency_key"])
	if err != nil {
		return failedSecretResult(err)
	}
	operation, err := generateOperationOf(key, requested, opts)
	if err != nil {
		return failedSecretResult(err)
	}
	outcome, err := s.secretStore.generateNamed(owner, secretOwners(r, owner), requested, opts, operation, rand.Reader)
	if err != nil {
		return failedSecretResult(err)
	}
	answer := generatedSecretAnswer(outcome, s.callerSecretNames(r, owner))
	return s.withSavedForSite(r, owner, answer, meta, outcome.Ref, outcome.CurrentRef)
}

// promoteSecretForOwner makes NAME.new current. Other arguments are ignored.
func (s *Server) promoteSecretForOwner(r *http.Request, owner string, name string) map[string]any {
	if name == "" {
		return failedSecretResult(errors.New("promote needs name"))
	}
	outcome, err := s.secretStore.promoteNamed(owner, secretOwners(r, owner), name)
	if err != nil {
		return failedSecretResult(err)
	}
	if outcome.Synced {
		s.kickBitwardenSync()
	}
	names := s.callerSecretNames(r, owner)
	previousName := outcome.Name + previousSecretSuffix
	currentMark := secretMarkFor(outcome.Ref, outcome.Name, names)
	previousMark := secretMarkFor(outcome.PreviousRef, previousName, names)
	nextStep := "The new value is now " + currentMark + ". The old one stays as " + previousMark + " for rollback."
	if outcome.Synced {
		nextStep = "The new value is now " + currentMark + ". The new password goes to Bitwarden by itself within a minute. The old one stays as " + previousMark + " for rollback."
	}
	return map[string]any{
		"status":    "ready",
		"promoted":  true,
		"current":   map[string]any{"secret_ref": outcome.Ref, "name": outcome.Name, "mark": currentMark},
		"previous":  map[string]any{"secret_ref": outcome.PreviousRef, "name": previousName, "mark": previousMark},
		"next_step": nextStep,
	}
}
