package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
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
const callRequestMaxBytes = 4 << 10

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
// job restored without the caller's text still never sends a value to be kept.
func callJournalBlock(job *shellJob) map[string]any {
	scope := historyScope(job.Caller)
	if scope == "" {
		scope = "operator"
	}
	block := map[string]any{"scope": scope}
	if len(job.SecretValues) == 0 {
		return block
	}
	if job.ToolName == "shell_exec" || job.ToolName == "" {
		secrets := map[string]string{}
		for name, value := range job.Env {
			if text, ok := value.(string); ok && slices.Contains(job.SecretValues, text) {
				secrets[name] = hiddenSecretText
				if known := job.callRequest.Secrets[name]; known != "" {
					secrets[name] = known
				}
			}
		}
		block["secrets"] = secrets
		rest := maps.Clone(job.Arguments)
		delete(rest, "env")
		if !sameJSON(redactSecretValues(rest, job.SecretValues), rest) {
			block["arguments"] = boundedCallArguments(mapValue(redactSecretValues(cloneMap(job.Arguments), job.SecretValues)))
		}
		return block
	}
	arguments := job.callRequest.Arguments
	if arguments == nil {
		arguments = job.Arguments
	}
	block["arguments"] = boundedCallArguments(mapValue(redactSecretValues(cloneMap(arguments), job.SecretValues)))
	return block
}

func sameJSON(a, b any) bool {
	left, errA := json.Marshal(a)
	right, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(left) == string(right)
}

// boundedCallArguments keeps the copy small: it travels beside the original.
func boundedCallArguments(args map[string]any) map[string]any {
	raw, err := json.Marshal(args)
	if err == nil && len(raw) <= callRequestMaxBytes {
		return args
	}
	names := slices.Sorted(maps.Keys(args))
	return map[string]any{"argument_names": names, "note": fmt.Sprintf("%d bytes of arguments with secrets not kept", len(raw))}
}
