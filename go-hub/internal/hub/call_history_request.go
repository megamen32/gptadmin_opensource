package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
)

// The executor writes down what each call asked for. Secrets reach it already
// filled in, so the Hub sends along what the caller wrote in their place. Only
// jobs with secrets need that: every other job is recorded as it is sent.

type callRequestKey struct{}

// callRequest is the caller's own text for the parts that held secrets.
type callRequest struct {
	Secrets   map[string]string
	Arguments map[string]any
}

const hiddenSecretText = "<secret>"

func withCallRequest(r *http.Request, request callRequest) *http.Request {
	if r == nil {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), callRequestKey{}, request))
}

func callRequestFrom(r *http.Request) callRequest {
	if r == nil {
		return callRequest{}
	}
	request, _ := r.Context().Value(callRequestKey{}).(callRequest)
	return request
}

// secretEnvTexts turns secret_env (name to reference) into recorded text.
func secretEnvTexts(secretEnv any) map[string]string {
	out := map[string]string{}
	for name, ref := range mapValue(secretEnv) {
		if key, ok := ref.(string); ok {
			out[name] = secretMarkText(key)
		}
	}
	return out
}

// callJournalBlock is what the executor records in place of secret values. A
// job restored without the caller's text still never sends a value to be kept,
// and a saved password typed into the text itself is masked as in any output.
func (s *Server) callJournalBlock(job *shellJob) map[string]any {
	scope := historyScope(job.Caller)
	if scope == "" {
		scope = "operator"
	}
	block := map[string]any{"scope": scope}
	shell := job.ToolName == "shell_exec" || job.ToolName == ""
	arguments := job.Arguments
	if shell {
		var secrets map[string]string
		arguments, secrets = shellCallText(job)
		if len(secrets) > 0 {
			block["secrets"] = secrets
		}
	} else if job.callRequest.Arguments != nil {
		arguments = job.callRequest.Arguments
	}
	written := headOfTexts(arguments, maskedTextBytes)
	masked, err := s.maskCallText(redactSecretValues(cloneMap(mapValue(written)), job.SecretValues))
	switch {
	case err != nil:
		block["arguments"] = argumentNames(arguments, "secret masking was unavailable")
	case !sameJSON(masked, written) || !shell && len(job.SecretValues) > 0:
		block["arguments"] = boundedCallArguments(mapValue(masked))
	}
	return block
}

// shellCallText is a command as its caller wrote it: marks stand where the Hub
// has put secret values into the environment.
func shellCallText(job *shellJob) (map[string]any, map[string]string) {
	arguments := cloneMap(job.Arguments)
	delete(arguments, "command")
	if job.Cmd != "" {
		arguments["cmd"] = job.Cmd
	}
	secrets := map[string]string{}
	for name, value := range job.Env {
		if text, ok := value.(string); ok && slices.Contains(job.SecretValues, text) {
			secrets[name] = hiddenSecretText
			if known := job.callRequest.Secrets[name]; known != "" {
				secrets[name] = known
			}
		}
	}
	delete(arguments, "env")
	env := map[string]any{}
	for name, value := range job.Env {
		mark, secret := secrets[name]
		if cmd, _ := arguments["cmd"].(string); secret && strings.HasPrefix(name, "GPTADMIN_MARK_") {
			arguments["cmd"] = strings.ReplaceAll(cmd, "${"+name+"}", mark)
			continue
		}
		if env[name] = value; secret {
			env[name] = mark
		}
	}
	if len(env) > 0 {
		arguments["env"] = env
	}
	return arguments, secrets
}

// maskCallText uses the mask of every output. The mark it leaves becomes the
// name of the secret when the call is read by somebody who may know it.
func (s *Server) maskCallText(value any) (any, error) {
	m, err := s.buildOutputMask(false, true, false, nil, nil)
	if err != nil {
		return nil, err
	}
	return m.value(value)
}

func sameJSON(a, b any) bool {
	left, errA := json.Marshal(a)
	right, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(left) == string(right)
}

const (
	// maskedTextBytes covers the longest text an executor can be set to record.
	maskedTextBytes     = 516 << 10
	keptTextBytes       = 8 << 10
	callRequestMaxBytes = 32 << 10
)

// headOfTexts shortens every longer text and says how much is missing.
func headOfTexts(value any, limit int) any {
	switch x := value.(type) {
	case string:
		if len(x) <= limit {
			return x
		}
		head := strings.TrimSuffix(shortText(x, limit), "…")
		return fmt.Sprintf("%s…[%d bytes not kept]", head, len(x)-len(head))
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = headOfTexts(item, limit)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for key, item := range x {
			out[key] = headOfTexts(item, limit)
		}
		return out
	}
	return value
}

// boundedCallArguments keeps the copy small: it travels beside the original.
func boundedCallArguments(args map[string]any) map[string]any {
	for _, candidate := range []map[string]any{args, mapValue(headOfTexts(args, keptTextBytes))} {
		if raw, err := json.Marshal(candidate); err == nil && len(raw) <= callRequestMaxBytes {
			return candidate
		}
	}
	return argumentNames(args, "too long to keep beside a secret")
}

func argumentNames(args map[string]any, note string) map[string]any {
	return map[string]any{"argument_names": slices.Sorted(maps.Keys(args)), "note": note}
}
