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
		return s.secretStatusForOwner(r, owner, args)
	default:
		return map[string]any{"status": "failed", "error": "unknown secret operation"}
	}
}

// secretScopeArg accepts scope as one string or a list of strings.
func secretScopeArg(raw any) ([]string, bool) {
	switch typed := raw.(type) {
	case nil:
		return nil, true
	case string:
		return []string{typed}, true
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			value, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, value)
		}
		return out, len(out) <= maxSecretScopeEntries
	case []string:
		return typed, len(typed) <= maxSecretScopeEntries
	default:
		return nil, false
	}
}

// lookupBeforeRequest finds remembered secrets that already answer a request:
// by name when one is given, else by any scope entry, narrowed by account.
// Without a name, NAME.new and NAME.old do not count when NAME is also found.
func (s *Server) lookupBeforeRequest(r *http.Request, owner string, meta SecretRequestMeta) []SecretMeta {
	owners := secretOwners(r, owner)
	if meta.Name != "" {
		return s.secretStore.findVisible(owners, SecretQuery{Name: meta.Name, Account: meta.Account})
	}
	for _, scope := range meta.Scope {
		records := currentOnlyCandidates(s.secretStore.findVisibleRecords(owners, SecretQuery{Scope: scope, Account: meta.Account}))
		if len(records) > 0 {
			out := make([]SecretMeta, 0, len(records))
			for _, record := range records {
				out = append(out, secretMetaFromPersisted(record))
			}
			return out
		}
	}
	return nil
}

func secretUseHint(ref string) map[string]any {
	return map[string]any{"$secret": ref}
}

var secretRequestArgs = map[string]bool{"label": true, "name": true, "scope": true, "account": true, "remember": true,
	"env_name": true, "ttl_seconds": true, "single_use": true, "generate": true, "promote": true, "idempotency_key": true}

func (s *Server) secretRequestForOwner(r *http.Request, owner string, args map[string]any) map[string]any {
	for key := range args {
		if !secretRequestArgs[key] {
			return map[string]any{"status": "failed", "error": "secret_request accepts only label, name, scope, account, remember, env_name, ttl_seconds, single_use, generate, promote and idempotency_key"}
		}
	}
	mode, generateOpts, err := secretRequestModeOf(args)
	if err != nil {
		return failedSecretResult(err)
	}
	if mode == requestModePromote {
		return s.promoteSecretForOwner(r, owner, strings.TrimSpace(firstString(args, "name")))
	}
	scope, ok := secretScopeArg(args["scope"])
	if !ok {
		return map[string]any{"status": "failed", "error": "scope must be a string or a list of at most 16 strings"}
	}
	meta := SecretRequestMeta{Name: strings.TrimSpace(firstString(args, "name")), Scope: scope, Account: strings.TrimSpace(firstString(args, "account"))}
	meta.Remember = meta.Name != "" || len(normalizeSecretScopes(scope)) > 0
	if mode == requestModeGenerate {
		return s.generateSecretForOwner(r, owner, args, meta, generateOpts)
	}
	remember, err := optionalBoolArg(args, "remember")
	if err != nil {
		return map[string]any{"status": "failed", "error": "remember must be a boolean"}
	}
	if args["remember"] != nil {
		meta.Remember = remember
	}
	if found := s.lookupBeforeRequest(r, owner, meta); len(found) == 1 {
		mark := secretMarkFor(found[0].Ref, found[0].Name, s.callerSecretNames(r, owner))
		return map[string]any{"status": "ready", "found": true, "secret_ref": found[0].Ref, "name": found[0].Name,
			"account": found[0].Account, "scope": found[0].Scope, "use": secretUseHint(found[0].Ref), "mark": mark,
			"next_step": "Write " + mark + " as is in a shell command or a password field. The real value is filled in; you never see it."}
	} else if len(found) > 1 {
		return map[string]any{"status": "choose", "found": true, "candidates": metasWithMarks(found, s.callerSecretNames(r, owner)),
			"next_step": "Several saved secrets match. Write the mark of the one you need (see mark) as is; or call again with account or name."}
	}
	label := firstString(args, "label")
	if label == "" {
		label = meta.Name
	}
	if label == "" && len(scope) > 0 {
		label = scope[0]
	}
	envName := firstString(args, "env_name")
	if envName == "" {
		envName = "GPTADMIN_SECRET"
	}
	ttl := s.cfg.SecretIngressTTL
	if seconds := intFromAny(args["ttl_seconds"]); seconds != 0 {
		ttl = time.Duration(seconds) * time.Second
	}
	singleUse, err := optionalBoolArg(args, "single_use")
	if err != nil {
		return map[string]any{"status": "failed", "error": "single_use must be a boolean"}
	}
	request, token, err := s.secretStore.createNamedRequest(owner, label, envName, ttl, singleUse, meta)
	if err != nil {
		return map[string]any{"status": "failed", "error": err.Error()}
	}
	out := map[string]any{
		"status":     request.Status,
		"request_id": request.Ref,
		"input_url":  strings.TrimRight(s.origin(r), "/") + "/secret-input/" + token,
		"secret_ref": request.Ref,
		"env_name":   request.EnvName,
		"file":       filepath.Join(s.cfg.SecretStoreDir, request.Ref+".json"),
		"expires_at": request.ExpiresAt,
		"use":        secretUseHint(request.Ref),
		"next_step":  "Nothing is saved for this yet. Show input_url to the human as a link; after they submit, pass use where the value is needed. To only check what is saved, call secret_status.",
		"found":      false,
	}
	if meta.Remember {
		out["remember"] = true
	}
	return s.withSavedForSite(r, owner, out, meta, request.Ref)
}

// secretStatusForOwner reads one secret's status, forgets it (forget:true), or,
// without secret_ref, lists saved secrets matching query/name/scope/account.
func (s *Server) secretStatusForOwner(r *http.Request, owner string, args map[string]any) map[string]any {
	allowed := map[string]bool{"secret_ref": true, "forget": true, "query": true, "name": true, "scope": true, "account": true}
	for key := range args {
		if !allowed[key] {
			return map[string]any{"status": "failed", "error": "secret_status accepts only secret_ref, forget, query, name, scope and account"}
		}
	}
	ref := firstString(args, "secret_ref")
	if forget, _ := args["forget"].(bool); forget {
		target := firstString(args, "secret_ref", "name")
		if target == "" {
			return map[string]any{"status": "failed", "error": "forget needs secret_ref or name"}
		}
		meta, err := s.secretStore.Forget(target, owner)
		if err != nil {
			return map[string]any{"status": "failed", "error": err.Error()}
		}
		return map[string]any{"status": "forgotten", "secret": meta}
	}
	if ref == "" {
		found := s.secretStore.findVisible(secretOwners(r, owner), SecretQuery{Text: firstString(args, "query"), Name: firstString(args, "name"),
			Scope: firstString(args, "scope"), Account: firstString(args, "account")})
		out := map[string]any{"status": "completed", "secrets": metasWithMarks(found, s.callerSecretNames(r, owner)), "count": len(found)}
		if sync := s.bitwardenStatusFor(); sync != nil {
			out["bitwarden_sync"] = sync
		}
		return out
	}
	secret, err := s.secretStore.Status(ref, s.secretStore.visibleOwner(ref, secretOwners(r, owner)))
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
	marked, err := s.markShellArgs(r, target, args)
	if err != nil {
		return nil, nil, err
	}
	return s.resolveSecretEnvForMarked(r, target, marked)
}

// resolveSecretEnvForMarked resolves the secret_env of arguments whose marks
// were already rewritten by markShellArgs.
func (s *Server) resolveSecretEnvForMarked(r *http.Request, target string, marked shellMarkArgs) (map[string]any, []string, error) {
	args := marked.args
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
	// The vault fills named slots with strings. Do not lose an invalid
	// top-level environment container while cloning it for that resolution.
	if rawEnv := args["env"]; rawEnv != nil {
		if _, ok := rawEnv.(map[string]any); !ok {
			return nil, nil, errInvalidQueueEnvironment
		}
	}
	env := cloneMap(mapValue(args["env"]))
	values := make([]string, 0, len(secretEnv))
	resolved := make(map[string]string, len(secretEnv))
	remoteScopes := map[string][]string{} // sites of secrets only the writer holds
	for envName, rawRef := range secretEnv {
		if !validSecretEnvName.MatchString(envName) {
			return nil, nil, ErrSecretInvalidEnvironment
		}
		ref, ok := rawRef.(string)
		if !ok || strings.TrimSpace(ref) == "" {
			return nil, nil, ErrSecretNotFound
		}
		key, isMark := markReferenceKey(ref)
		if isMark {
			ref = key
		}
		_, fromMark := marked.env[envName]
		if value, exists := resolved[ref]; exists {
			if err := remoteMarkHostError(fromMark, ref, remoteScopes[ref], args); err != nil {
				return nil, nil, err
			}
			env[envName] = value
			continue
		}
		value, err := s.resolveCallerSecret(r, ref, owner, requestVaultUses(r))
		if errors.Is(err, ErrSecretNotFound) {
			// The vault is on the writer, so this node cannot name the value
			// from its own store when the command prints it.
			if value, remoteScopes[ref], err = s.resolveNodeWriterSecret(r, target, ref, args); err == nil {
				requestVaultUses(r).nameEcho(value, ref)
				err = remoteMarkHostError(fromMark, ref, remoteScopes[ref], args)
			}
		}
		if fromMark || isMark {
			err = markUnknownFor(ref, err)
		} else {
			err = explicitReferenceError(err)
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
	if len(j.SecretValues) == 0 {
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
		if len(j.SecretValues) == 0 {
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

const secretRequestRule = "For authorized built-in secrets only, secret_request with name or scope reuses a saved secret or returns input_url for the human. Never ask for secrets in chat."
const secretRequestExample = `secret_request({scope:"github.com"})`
const secretCredentialHint = "With authorized Hub access, use secret_request for a credential the human must supply."

func secretHubTools() []map[string]any {
	return []map[string]any{
		{
			"name":        "secret_request",
			"description": "Need a password, token or key? " + secretRequestExample + " reuses one or returns input_url. generate:true makes a new one; promote:true makes it current.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
				"label":           map[string]any{"type": "string", "minLength": 1, "description": "Shown to the human"},
				"name":            map[string]any{"type": "string", "description": "Stable name for reuse"},
				"scope":           map[string]any{"description": "Site or app; string or array"},
				"account":         map[string]any{"type": "string", "description": "Login it belongs to"},
				"remember":        map[string]any{"type": "boolean"},
				"env_name":        map[string]any{"type": "string"},
				"single_use":      map[string]any{"type": "boolean", "description": "Retire the reference on first resolution for execution."},
				"ttl_seconds":     map[string]any{"type": "integer", "minimum": 60, "maximum": 3600},
				"generate":        map[string]any{"description": "true or {length 12-128, symbols}: new random password"},
				"promote":         map[string]any{"type": "boolean", "description": "With name: NAME.new becomes current"},
				"idempotency_key": map[string]any{"type": "string", "description": "With generate: repeat the call with the same key after a lost answer to get the same secret"},
			}, "additionalProperties": false},
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": false},
		},
		{
			"name":        "secret_status",
			"description": "Check status by secret_ref or list saved secrets by name/query/scope/account without values. forget:true deletes by secret_ref or name.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"secret_ref": map[string]any{"type": "string"}, "forget": map[string]any{"type": "boolean"},
				"name": map[string]any{"type": "string"}, "query": map[string]any{"type": "string"}, "scope": map[string]any{"type": "string"}, "account": map[string]any{"type": "string"}}, "additionalProperties": false},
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

func isSecretHubTool(name string) bool {
	switch name {
	case "secret_request", "secret_status":
		return true
	}
	return false
}

// substituteSecretArgsForRequest resolves {"$secret": ref-or-name} placeholders in
// tool arguments for the authenticated owner. The plaintexts are returned for
// redaction of the call's receipts and results.
func (s *Server) substituteSecretArgsForRequest(r *http.Request, args map[string]any) (map[string]any, []string, error) {
	owner := secretOwnerFingerprint(r)
	if owner == "" || s.secretStore == nil || s.secretStoreErr != nil {
		return nil, nil, ErrSecretNotFound
	}
	resolved, values, err := substituteSecretPlaceholders(args, func(ref string) (string, error) {
		key, isMark := markReferenceKey(ref)
		if !isMark {
			value, err := s.resolveCallerSecret(r, ref, owner, requestVaultUses(r))
			return value, explicitReferenceError(err)
		}
		value, err := s.resolveCallerSecret(r, key, owner, requestVaultUses(r))
		return value, markUnknownFor(key, err)
	})
	if err != nil {
		return nil, nil, err
	}
	return resolved.(map[string]any), values, nil
}

// mcpConfigHeaderSecretValues protects literal credentials supplied by the
// operator's private header file as well as values resolved from the vault.
// Only the authorized queued payload retains them; history and receipts use
// the same redaction dictionary as other secret-bearing calls.
func mcpConfigHeaderSecretValues(tool string, args map[string]any) []string {
	action, _ := args["action"].(string)
	if tool != "mcp_manage" || action != "upsert" {
		return nil
	}
	config, _ := args["config"].(map[string]any)
	return mergeMCPSecretValues(
		mcpHeaderMapSecretValues(config["headers"]),
		mcpHeaderMapSecretValues(config["protected_headers"]),
		mcpHeaderMapSecretValues(config["protected_env"]),
	)
}

// The admin HTTP form builds map[string]string, while decoded MCP arguments use
// map[string]any. Both must receive the same history and receipt protection.
func mcpHeaderMapSecretValues(raw any) []string {
	var values []string
	add := func(name, value string) {
		if value == "" {
			return
		}
		values = append(values, value)
		if strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Proxy-Authorization") {
			trimmed := strings.TrimSpace(value)
			if at := strings.IndexAny(trimmed, " \t"); at >= 0 {
				if credential := strings.TrimSpace(trimmed[at+1:]); credential != "" {
					values = append(values, credential)
				}
			}
		}
	}
	switch headers := raw.(type) {
	case map[string]string:
		for name, value := range headers {
			add(name, value)
		}
	case map[string]any:
		for name, rawValue := range headers {
			if value, ok := rawValue.(string); ok {
				add(name, value)
			}
		}
	}
	return values
}

func mergeMCPSecretValues(groups ...[]string) []string {
	var merged []string
	seen := make(map[string]bool)
	for _, group := range groups {
		for _, value := range group {
			if value != "" && !seen[value] {
				seen[value] = true
				merged = append(merged, value)
			}
		}
	}
	return merged
}
