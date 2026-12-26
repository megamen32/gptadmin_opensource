package hub

import (
	"encoding/json"
	"fmt"
	"strings"
)

// A generate call may carry an idempotency_key. The saved record remembers
// digests of the key and of the call, so a repeated call gets the same secret
// back for as long as that secret exists, also after promote or a restart.

// generateOperation identifies one generate call. The zero value means the
// caller gave no key.
type generateOperation struct {
	Key     string
	Request string
}

// parseGenerateKey reads idempotency_key. Absent means no key.
func parseGenerateKey(raw any) (string, error) {
	if raw == nil {
		return "", nil
	}
	key, ok := raw.(string)
	if !ok || strings.TrimSpace(key) == "" || len(key) > idempotencyKeyMax {
		return "", fmt.Errorf("idempotency_key must be a nonempty string of at most %d bytes", idempotencyKeyMax)
	}
	return key, nil
}

func generateOperationOf(key string, requested generateRequest, opts generateOptions) (generateOperation, error) {
	if key == "" {
		return generateOperation{}, nil
	}
	requested.Name = lowerName(requested.Name)
	requested.Scope = normalizeSecretScopes(requested.Scope)
	call, err := json.Marshal(struct {
		Request generateRequest
		Options generateOptions
	}{requested, opts})
	if err != nil {
		return generateOperation{}, err
	}
	return generateOperation{Key: sha256Hex([]byte(key)), Request: sha256Hex(call)}, nil
}

// planGenerateReplay finds the secret that an earlier call with the same key
// saved. A key that belongs to a different call is refused.
func planGenerateReplay(requests map[string]persistedSecretRequest, owner string, operation generateOperation) (generatedPlan, bool) {
	if operation.Key == "" {
		return generatedPlan{}, false
	}
	for ref, request := range requests {
		if firstNonEmptyText(request.GeneratedBy, request.OwnerFingerprint) != owner || request.GenerateKey != operation.Key || !readyRemembered(request) {
			continue
		}
		if request.GenerateRequest != operation.Request {
			return generatedPlan{Action: generatePlanRefuse,
				Refusal: "this idempotency_key was used for a different generate call; use a new key"}, true
		}
		plan := generatedPlan{Action: generatePlanExisting, Name: request.Name, Existing: ref}
		if base, ok := strings.CutSuffix(request.Name, replacementSecretSuffix); ok {
			plan.Current, _ = findVisibleNamed(requests, ownedBy(owner), owner, base)
		}
		return plan, true
	}
	return generatedPlan{}, false
}
