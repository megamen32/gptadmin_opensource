package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

func secretOwnerFingerprint(r *http.Request) string {
	if r == nil {
		return ""
	}
	if claims, ok := r.Context().Value(authClaimsContextKey{}).(map[string]any); ok {
		if subject := firstString(claims, "sub", "client_id"); subject != "" {
			return secretOwnerFingerprintValue("claim:" + subject)
		}
	}
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authorization), "bearer ") {
		if token := strings.TrimSpace(authorization[7:]); token != "" {
			return secretOwnerFingerprintValue("bearer:" + token)
		}
	}
	return ""
}

func secretOwnerFingerprintValue(value string) string {
	digest := sha256.Sum256([]byte("gptadmin-secret-owner\x00" + value))
	return hex.EncodeToString(digest[:])
}

func (s *Server) secretToolForRequest(r *http.Request, name string, args map[string]any) any {
	if s.secretStoreErr != nil || s.secretStore == nil {
		return map[string]any{"status": "failed", "error": "secret input is unavailable"}
	}
	owner := secretOwnerFingerprint(r)
	if owner == "" {
		return map[string]any{"status": "failed", "error": "authenticated secret owner is required", "next_step": secretCredentialHint}
	}
	switch name {
	case "secret_request":
		return s.secretRequestForOwner(r, owner, args)
	case "secret_status":
		return s.secretStatusForOwner(owner, args)
	default:
		return map[string]any{"status": "failed", "error": "unknown secret operation"}
	}
}

func (s *Server) secretRequestForOwner(r *http.Request, owner string, args map[string]any) map[string]any {
	for key := range args {
		if key != "label" && key != "env_name" && key != "ttl_seconds" && key != "single_use" {
			return map[string]any{"status": "failed", "error": "secret_request accepts only label, env_name, ttl_seconds and single_use"}
		}
	}
	label := firstString(args, "label")
	envName := firstString(args, "env_name")
	if envName == "" {
		envName = "GPTADMIN_SECRET"
	}
	ttl := s.cfg.SecretIngressTTL
	if seconds := intFromAny(args["ttl_seconds"]); seconds != 0 {
		ttl = time.Duration(seconds) * time.Second
	}
	singleUse, valid := args["single_use"].(bool)
	if _, supplied := args["single_use"]; supplied && !valid {
		return map[string]any{"status": "failed", "error": "single_use must be a boolean"}
	}
	request, token, err := s.secretStore.createRequest(owner, label, envName, ttl, singleUse)
	if err != nil {
		return map[string]any{"status": "failed", "error": err.Error()}
	}
	return map[string]any{
		"status":     request.Status,
		"request_id": request.Ref,
		"input_url":  strings.TrimRight(s.origin(r), "/") + "/secret-input/" + token,
		"secret_ref": request.Ref,
		"env_name":   request.EnvName,
		"file":       filepath.Join(s.cfg.SecretStoreDir, request.Ref+".json"),
		"expires_at": request.ExpiresAt,
	}
}

func (s *Server) secretStatusForOwner(owner string, args map[string]any) map[string]any {
	for key := range args {
		if key != "secret_ref" {
			return map[string]any{"status": "failed", "error": "secret_status accepts only secret_ref"}
		}
	}
	ref := firstString(args, "secret_ref")
	if ref == "" {
		return map[string]any{"status": "failed", "error": "secret_ref is required"}
	}
	secret, err := s.secretStore.Status(ref, owner)
	if err != nil {
		return map[string]any{"status": "failed", "error": err.Error()}
	}
	return map[string]any{
		"status":     secret.Status,
		"secret_ref": secret.Ref,
		"env_name":   secret.EnvName,
		"file":       filepath.Join(s.cfg.SecretStoreDir, secret.Ref+".json"),
		"expires_at": secret.ExpiresAt,
	}
}

func (s *Server) resolveSecretEnvForRequest(r *http.Request, target string, args map[string]any) (map[string]any, []string, error) {
	cloned := cloneMap(args)
	raw, present := args["secret_env"]
	if !present {
		return cloned, nil, nil
	}
	if !strings.HasPrefix(target, "shell:") {
		return nil, nil, ErrSecretNotFound
	}
	secretEnv, ok := raw.(map[string]any)
	if !ok {
		return nil, nil, ErrSecretInvalidEnvironment
	}
	owner := secretOwnerFingerprint(r)
	if owner == "" || s.secretStore == nil || s.secretStoreErr != nil {
		return nil, nil, ErrSecretNotFound
	}
	env := cloneMap(mapValue(args["env"]))
	values := make([]string, 0, len(secretEnv))
	resolved := make(map[string]string, len(secretEnv))
	for envName, rawRef := range secretEnv {
		if !validSecretEnvName.MatchString(envName) {
			return nil, nil, ErrSecretInvalidEnvironment
		}
		ref, ok := rawRef.(string)
		if !ok || strings.TrimSpace(ref) == "" {
			return nil, nil, ErrSecretNotFound
		}
		if value, exists := resolved[ref]; exists {
			env[envName] = value
			continue
		}
		value, err := s.secretStore.Resolve(ref, owner)
		if errors.Is(err, ErrSecretNotFound) {
			value, err = s.resolveNodeWriterSecret(r, target, ref, args)
		}
		if err != nil {
			return nil, nil, err
		}
		resolved[ref] = value
		env[envName] = value
		values = append(values, value)
	}
	delete(cloned, "secret_env")
	cloned["env"] = env
	return cloned, values, nil
}

// Persist only the redaction dictionary needed for an outstanding callback.
// The existing issuer-local secret-store cipher binds it to this task ID.
// Completed/cancelled records shed the dictionary automatically.
const receiptSecretNamespace = "original-receipt-redaction"

func (s *Server) sealOriginalReceiptSecrets(j *shellJob) (json.RawMessage, error) {
	if j.Status != "running" && firstString(mapValue(j.Error), "code") != "orphaned_running_task" {
		return nil, nil
	}
	if len(j.receiptRedactionSealed) > 0 {
		return j.receiptRedactionSealed, nil
	}
	if len(j.SecretValues) == 0 || s.receiptCopyGeneration() == "" {
		return nil, nil
	}
	data, err := json.Marshal(j.SecretValues)
	if err != nil {
		return nil, err
	}
	sealed, err := s.sealPendingValue(receiptSecretNamespace, j.ID, data)
	if err == nil {
		j.receiptRedactionSealed = sealed
	}
	return sealed, err
}
func (s *Server) originalReceiptSecrets(j *shellJob) ([]string, error) {
	if len(j.receiptRedactionSealed) == 0 {
		if len(j.SecretValues) == 0 || s.receiptCopyGeneration() == "" {
			return nil, nil
		}
		return j.SecretValues, nil
	}
	plain, err := s.openPendingValue(receiptSecretNamespace, j.ID, j.receiptRedactionSealed)
	if err != nil {
		return nil, err
	}
	var values []string
	if json.Unmarshal(plain, &values) != nil || len(values) == 0 {
		return nil, errors.New("invalid original receipt redaction")
	}
	return values, nil
}

func redactSecretValues(value any, secrets []string) any {
	return receiptredaction.Values(value, secrets)
}

const secretRequestRule = "Need a password, token or key from the human? Call secret_request now and give them its input_url; never ask for secrets in chat or ask the human to place keys on servers manually."
const secretRequestExample = `secret_request({label:"Database password"})`
const secretCredentialHint = "With authorized Hub access, use secret_request for a credential the human must supply."

func secretHubTools() []map[string]any {
	return []map[string]any{
		{
			"name":        "secret_request",
			"description": "Need a password, token or API key from the user? Call " + secretRequestExample + " and share input_url for one-time browser entry.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
				"label":       map[string]any{"type": "string", "minLength": 1},
				"env_name":    map[string]any{"type": "string"},
				"single_use":  map[string]any{"type": "boolean", "description": "Retire the reference on first resolution for execution."},
				"ttl_seconds": map[string]any{"type": "integer", "minimum": 60, "maximum": 3600},
			}, "required": []string{"label"}, "additionalProperties": false},
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": false},
		},
		{
			"name":        "secret_status",
			"description": "Read secret request status and metadata without returning the value.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"secret_ref": map[string]any{"type": "string", "minLength": 1}}, "required": []string{"secret_ref"}, "additionalProperties": false},
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": false},
		},
	}
}

func secretAppsTools() []map[string]any {
	readExec := []map[string]any{{"type": "oauth2", "scopes": []string{"gptadmin.read", "gptadmin.exec"}}}
	tools := secretHubTools()
	for _, tool := range tools {
		tool["title"] = tool["name"]
		tool["outputSchema"] = map[string]any{"type": "object", "additionalProperties": true}
		tool["securitySchemes"] = readExec
		tool["_meta"] = map[string]any{
			"securitySchemes":                readExec,
			"openai/toolInvocation/invoking": "Waiting for secure input…",
			"openai/toolInvocation/invoked":  "Secure input request ready.",
		}
	}
	return tools
}
