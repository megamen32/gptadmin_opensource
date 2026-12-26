package mcpclient

import (
	"context"
	"errors"
	"maps"
	"net/http"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

type interactionKey struct{}

// WithInteraction declares, for the requests of this context, that a modern
// child may answer with a question to the person or with a Task. Only a caller
// that keeps such an answer and brings its continuation back may use it.
func WithInteraction(ctx context.Context) context.Context {
	return context.WithValue(ctx, interactionKey{}, true)
}

// withInteraction edits the metadata object that the request builders have just
// made for this one request.
func withInteraction(ctx context.Context, method string, params any) any {
	if ctx.Value(interactionKey{}) != true {
		return params
	}
	switch method {
	case "tools/call", "tasks/get", "tasks/update", "tasks/cancel":
	default:
		return params
	}
	input, _ := params.(map[string]any)
	meta, _ := input["_meta"].(map[string]any)
	declared, _ := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
	if declared == nil {
		return params
	}
	extensions, _ := declared["extensions"].(map[string]any)
	caps, next := maps.Clone(declared), maps.Clone(extensions)
	if next == nil {
		next = map[string]any{}
	}
	next[childTasksExtension] = map[string]any{}
	caps["extensions"] = next
	caps["elicitation"] = map[string]any{"form": map[string]any{}, "url": map[string]any{}}
	meta["io.modelcontextprotocol/clientCapabilities"] = caps
	return input
}

// AnswerTool repeats a call that ended in a question, together with the
// person's answers and the server's own opaque state.
func (c *Client) AnswerTool(ctx context.Context, agent supervisor.Agent, name string, arguments, meta, responses map[string]any, state, scope string) (map[string]any, error) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	params := map[string]any{"name": name, "arguments": arguments}
	if len(responses) > 0 {
		params["inputResponses"] = responses
	}
	if state != "" {
		params["requestState"] = state
	}
	if len(meta) > 0 {
		params["_meta"] = meta
	}
	return c.RequestScoped(WithInteraction(ctx), agent, scope, "tools/call", params)
}

// ChildRefused reports that the child itself answered this request with a
// JSON-RPC error, so nothing about its outcome is unknown.
func ChildRefused(err error) bool {
	var application *rpcApplicationError
	return errors.As(err, &application)
}

const codeMethodMissing = -32601

// MethodMissing reports that the child has no such method, so that there is
// nothing to list, as opposed to a child that failed or cannot be reached.
func MethodMissing(err error) bool {
	var application *rpcApplicationError
	return errors.As(err, &application) && application.code == codeMethodMissing
}

// NotOffered reports a list that the child does not have, or keeps from this
// caller with HTTP 403. Clients ask for these lists unasked on connecting. A
// refused read or call stays an error with its reason.
func NotOffered(method string, err error) bool {
	if MethodMissing(err) {
		return true
	}
	switch method {
	case "prompts/list", "resources/list", "resources/templates/list", "completion/complete":
		var status *httpStatusError
		return errors.As(err, &status) && status.status == http.StatusForbidden && !IsAuthorizationRequired(err)
	}
	return false
}

// lacksFeature spares a stdio child a request that it never declared: some
// answer an unknown method with silence and would hold their pipe.
func lacksFeature(greeting map[string]any, method string) bool {
	feature := map[string]string{"prompts/list": "prompts", "prompts/get": "prompts", "completion/complete": "completions", "resources/templates/list": "resources"}[method]
	declared, known := greeting["capabilities"].(map[string]any)
	_, offered := declared[feature]
	return feature != "" && known && !offered
}

// DefinitionFingerprint identifies the exact server definition of a child.
func DefinitionFingerprint(agent supervisor.Agent) string {
	_, _, fingerprint := effectiveDefinition(agent)
	return fingerprint
}
