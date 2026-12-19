package mcpclient

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

const childTasksExtension = "io.modelcontextprotocol/tasks"

type childTaskCapabilityKey struct{}

func withChildTaskCapability(ctx context.Context, agent supervisor.Agent, method string, params any) any {
	if ctx.Value(childTaskCapabilityKey{}) != true || !agent.TaskBridge || agent.ProtocolVersion != modernProtocolVersion ||
		(method != "tools/call" && method != "tasks/get") {
		return params
	}
	input, _ := params.(map[string]any)
	meta, _ := input["_meta"].(map[string]any)
	if meta == nil {
		return params
	}
	caps, _ := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
	extensions, _ := caps["extensions"].(map[string]any)
	next := make(map[string]any, len(extensions)+1)
	for k, v := range extensions {
		next[k] = v
	}
	next[childTasksExtension] = map[string]any{}
	meta["io.modelcontextprotocol/clientCapabilities"] = map[string]any{"extensions": next}
	return input
}

func supportsChildTasks(discovery map[string]any) bool {
	caps, _ := discovery["capabilities"].(map[string]any)
	extensions, _ := caps["extensions"].(map[string]any)
	flag, ok := extensions[childTasksExtension].(map[string]any)
	return discovery["resultType"] == "complete" && modernDiscoverySupports(discovery) && ok && len(flag) == 0
}

func childTaskDelay(result map[string]any) time.Duration {
	rate, _ := result["pollIntervalMs"].(float64)
	if rate < 250 {
		return 250 * time.Millisecond
	}
	if rate > float64(time.Hour/time.Millisecond) {
		return time.Hour
	}
	return time.Duration(rate) * time.Millisecond
}

// CallToolBoundWithTasks is only used from an already admitted Job. The child
// handle never leaves the executor: the owning Hub Job is the only downstream
// receipt. Reconnect of the downstream HTTP client does not cancel this work.
// A lost upstream response never causes a new invocation.
func (c *Client) CallToolBoundWithTasks(ctx context.Context, agent supervisor.Agent, name string,
	arguments, meta map[string]any, scope string, checkpoint func(ChildTaskContinuation) error) (map[string]any, error) {
	if !agent.TaskBridge || agent.OwnerProfileID == "" || scope == "" ||
		agent.ProtocolVersion != modernProtocolVersion || agent.Transport != "streamable-http" || agent.ProtocolAdapter != "" {
		return nil, errors.New("mcp child: Tasks bridge requires an opted-in owner-bound modern HTTP child")
	}
	discovery, err := c.RequestScoped(ctx, agent, scope, "server/discover", nil)
	if err != nil {
		return nil, err
	}
	if !supportsChildTasks(discovery) {
		return c.CallToolScopedWithMeta(ctx, agent, name, arguments, meta, scope)
	}
	ctx = context.WithValue(ctx, childTaskCapabilityKey{}, true)
	result, err := c.CallToolScopedWithMeta(ctx, agent, name, arguments, meta, scope)
	if err != nil || result["resultType"] != "task" {
		return result, err
	}
	id, _ := result["taskId"].(string)
	if strings.TrimSpace(id) == "" || len(id) > 1024 {
		return nil, errors.New("mcp child: invalid Tasks receipt; upstream outcome is unknown; do not retry")
	}
	if fingerprint, ok := childTaskRecoveryFingerprint(agent); ok {
		deadline, bounded := ctx.Deadline()
		if !bounded || checkpoint == nil || checkpoint(ChildTaskContinuation{
			TaskID: id, Binding: fingerprint, ExpiresAt: deadline.UnixMilli(),
			PollMS: childTaskDelay(result).Milliseconds(),
		}) != nil {
			return nil, errors.New("mcp child: Tasks receipt could not be saved; upstream outcome is unknown; do not retry")
		}
	}
	return c.pollChildTask(ctx, agent, scope, id, childTaskDelay(result))
}

// ChildTaskContinuation is an executor-private reference to an already
// started child task, never a request to execute any work.
type ChildTaskContinuation struct {
	TaskID    string
	Binding   string
	ExpiresAt int64
	PollMS    int64
}

func childTaskRecoveryFingerprint(agent supervisor.Agent) (string, bool) {
	// There is no proof that OAuth reauthorization or protected-header
	// rotation after this executor dies still represents the same account.
	// Likewise, session-oriented children must not be reconnected implicitly.
	if !agent.TaskBridge || agent.OwnerProfileID == "" || !agent.Enabled ||
		agent.Transport != "streamable-http" || agent.ProtocolVersion != modernProtocolVersion ||
		agent.ConnectionMode != "stateless" || agent.ProtocolAdapter != "" || agent.OAuth != nil ||
		agent.HeaderCredential != "" || agent.AdminAttached {
		return "", false
	}
	endpoint, err := url.Parse(agent.URL)
	if err != nil || endpoint.User != nil || (endpoint.Scheme != "https" &&
		!(endpoint.Scheme == "http" && (endpoint.Hostname() == "127.0.0.1" || endpoint.Hostname() == "::1"))) {
		return "", false
	}
	if _, err := resolvedRemoteHeaders(agent, false); err != nil {
		return "", false
	}
	_, _, fingerprint := effectiveDefinition(agent)
	return fingerprint, true
}

func (c *Client) ResumeChildTask(ctx context.Context, agent supervisor.Agent, scope string,
	continuation ChildTaskContinuation) (map[string]any, error) {
	fingerprint, ok := childTaskRecoveryFingerprint(agent)
	if !ok || fingerprint != continuation.Binding || ValidateScope(scope) != nil ||
		strings.TrimSpace(continuation.TaskID) == "" || len(continuation.TaskID) > 1024 ||
		continuation.PollMS < 250 || continuation.PollMS > time.Hour.Milliseconds() {
		return nil, errors.New("mcp child: original Tasks binding cannot be verified; do not retry")
	}
	deadline := time.UnixMilli(continuation.ExpiresAt)
	now := time.Now()
	if !deadline.After(now) || deadline.After(now.Add(time.Minute)) {
		return nil, errors.New("mcp child: original Tasks polling deadline expired; do not retry")
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	return c.pollChildTask(context.WithValue(ctx, childTaskCapabilityKey{}, true), agent, scope,
		continuation.TaskID, time.Duration(continuation.PollMS)*time.Millisecond)
}

func (c *Client) pollChildTask(ctx context.Context, agent supervisor.Agent, scope, id string, delay time.Duration) (map[string]any, error) {
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, errors.New("mcp child: Tasks polling ended before a known outcome; do not retry")
		case <-timer.C:
		}
		result, err := c.RequestScoped(ctx, agent, scope, "tasks/get", map[string]any{"taskId": id})
		if err != nil || result["taskId"] != id || result["resultType"] != "complete" {
			return nil, errors.New("mcp child: Tasks polling did not return this receipt; upstream outcome is unknown; do not retry")
		}
		switch result["status"] {
		case "working":
			delay = childTaskDelay(result)
			continue
		case "completed":
			complete, ok := result["result"].(map[string]any)
			if ok && complete["resultType"] != "task" && complete["taskId"] == nil {
				return complete, nil
			}
			return nil, errors.New("mcp child: malformed terminal Tasks result; do not retry")
		case "failed":
			return nil, errors.New("mcp child: original upstream task failed; do not retry automatically")
		case "cancelled":
			return nil, errors.New("mcp child: original upstream task was cancelled")
		case "input_required":
			return nil, errors.New("mcp child: original upstream task requires input unsupported by this legacy connection; do not retry")
		default:
			return nil, errors.New("mcp child: unknown upstream task status; do not retry")
		}
	}
}
