package hub

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Effects for generated secrets. Each change is one state save. A failed save
// restores the in-memory map and removes only the record this call wrote, so
// the current secret is never touched by a failure.

// generatedOutcome reports the secret a generate call saved or returned again.
type generatedOutcome struct {
	Created     bool
	Ref         string
	Name        string
	CurrentRef  string
	CurrentName string
}

// promoteOutcome reports the result of promote: NAME is now Ref, NAME.old is PreviousRef.
type promoteOutcome struct {
	Name        string
	Ref         string
	PreviousRef string
	Synced      bool
}

// generateNamed saves a generated secret as the plan says. Nothing is ever
// retired here: the existing secret keeps its record and its name. Fields the
// caller did not give are taken from the current secret of the same name.
func (s *SecretStore) generateNamed(owner string, owners []string, requested generateRequest, opts generateOptions, operation generateOperation, random io.Reader) (generatedOutcome, error) {
	if strings.TrimSpace(owner) == "" {
		return generatedOutcome{}, ErrSecretInvalidOwner
	}
	name := strings.TrimSpace(requested.Name)
	account := strings.TrimSpace(requested.Account)

	s.mu.Lock()
	defer s.mu.Unlock()
	plan, replayed := planGenerateReplay(s.requests, owner, operation)
	if !replayed {
		plan = planGenerate(s.requests, s.visibleFunc(owners), owner, name, normalizeSecretScopes(requested.Scope), account)
	}
	switch plan.Action {
	case generatePlanRefuse:
		return generatedOutcome{}, errors.New(plan.Refusal)
	case generatePlanExisting:
		return generatedOutcome{Ref: plan.Existing, Name: plan.Name, CurrentRef: plan.Current, CurrentName: nameIfCurrent(plan.Current, name)}, nil
	}
	var current *persistedSecretRequest
	if plan.Action == generatePlanReplace {
		record := s.requests[plan.Current]
		current = &record
	}
	fields := generateFieldsFor(requested, current)
	if !validSecretEnvName.MatchString(fields.EnvName) {
		return generatedOutcome{}, ErrSecretInvalidEnvironment
	}
	if fields.Label == "" {
		return generatedOutcome{}, ErrSecretInvalidLabel
	}

	value, err := generateSecretValue(random, opts)
	if err != nil {
		return generatedOutcome{}, fmt.Errorf("generate secret: %w", err)
	}
	ref, err := randomSecretString(18)
	if err != nil {
		return generatedOutcome{}, fmt.Errorf("create secret reference: %w", err)
	}
	// No input link is ever issued for a generated secret; the hash only fills
	// the field that the state validation requires.
	unusedToken, err := randomSecretString(32)
	if err != nil {
		return generatedOutcome{}, fmt.Errorf("create secret token: %w", err)
	}
	persisted := persistedSecretRequest{
		Name:             plan.Name,
		Scope:            fields.Scope,
		Account:          fields.Account,
		Remember:         true,
		Ref:              ref,
		TokenHash:        hashSecretToken(unusedToken),
		OwnerFingerprint: owner,
		Label:            fields.Label,
		EnvName:          fields.EnvName,
		Status:           "ready",
		CreatedAt:        s.now().UnixNano(),
		ExpiresAt:        rememberedSecretExpiry,
		GenerateKey:      operation.Key,
		GenerateRequest:  operation.Request,
	}
	if err := s.writeEncryptedRecord(ref, []byte(value)); err != nil {
		return generatedOutcome{}, err
	}
	previous := s.requests
	next := make(map[string]persistedSecretRequest, len(previous)+1)
	for key, request := range previous {
		next[key] = request
	}
	next[ref] = persisted
	s.requests = next
	if err := s.saveStateLocked(); err != nil {
		s.requests = previous
		if cleanupErr := os.Remove(s.recordPath(ref)); cleanupErr != nil && !errors.Is(cleanupErr, os.ErrNotExist) {
			return generatedOutcome{}, fmt.Errorf("persist generated secret: %w (cleanup: %v)", err, cleanupErr)
		}
		return generatedOutcome{}, err
	}
	return generatedOutcome{Created: true, Ref: ref, Name: plan.Name, CurrentRef: plan.Current, CurrentName: nameIfCurrent(plan.Current, name)}, nil
}

// promoteNamed makes NAME.new current in one state save. Only an earlier NAME.old
// record is removed, and only after the save succeeded.
func (s *SecretStore) promoteNamed(owner string, owners []string, name string) (promoteOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	plan := planPromote(s.requests, s.visibleFunc(owners), owner, name)
	if plan.Refusal != "" {
		return promoteOutcome{}, errors.New(plan.Refusal)
	}
	previous := s.requests
	s.requests = plan.Requests
	if err := s.saveStateLocked(); err != nil {
		s.requests = previous
		return promoteOutcome{}, err
	}
	s.removeRetiredRecordsLocked(previous)
	return promoteOutcome{Name: name, Ref: plan.Next, PreviousRef: plan.Current, Synced: plan.Synced}, nil
}

// visibleFunc adapts the owner's namespaces for the pure planners. Call it
// with s.mu held.
func (s *SecretStore) visibleFunc(owners []string) func(persistedSecretRequest) bool {
	sets := s.sets
	return func(request persistedSecretRequest) bool {
		return visibleNamespace(owners, sets, request.OwnerFingerprint)
	}
}

func nameIfCurrent(currentRef, name string) string {
	if currentRef == "" {
		return ""
	}
	return name
}
