package mcpclient

import (
	"context"
	"errors"
	"maps"
	"sort"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

// SetProtectedEnvironment installs the owner-side resolver for protected stdio
// credentials. The resolved values are never merged into the registry Agent.
func (c *Client) SetProtectedEnvironment(resolver func(supervisor.Agent) (map[string]string, error)) {
	c.mu.Lock()
	c.protectedEnvironment = resolver
	c.mu.Unlock()
}

func protectedStdioRequirement(agent supervisor.Agent, resolverAvailable bool) (bool, error) {
	if agent.EnvCredential == "" {
		return false, nil
	}
	if !resolverAvailable {
		return false, errors.New("protected MCP environment is unavailable")
	}
	if _, err := supervisor.ProtectedEnvironmentBinding(agent); err != nil {
		return false, errors.New("protected MCP environment is unavailable")
	}
	return true, nil
}

func validatedProtectedStdioEnvironment(agent supervisor.Agent, values map[string]string) (map[string]string, error) {
	if agent.EnvCredential == "" {
		if len(values) != 0 {
			return nil, errors.New("protected MCP environment is unavailable")
		}
		return nil, nil
	}
	if _, err := supervisor.ProtectedEnvironmentBinding(agent); err != nil {
		return nil, errors.New("protected MCP environment is unavailable")
	}
	if err := supervisor.ValidateProtectedEnvironment(agent, values); err != nil {
		return nil, errors.New("protected MCP environment is unavailable")
	}
	return maps.Clone(values), nil
}

func (c *Client) resolveProtectedStdioEnvironment(agent supervisor.Agent) (map[string]string, error) {
	c.mu.Lock()
	resolver := c.protectedEnvironment
	c.mu.Unlock()
	required, err := protectedStdioRequirement(agent, resolver != nil)
	if err != nil || !required {
		return nil, err
	}
	values, err := resolver(agent)
	if err != nil {
		return nil, errors.New("protected MCP environment is unavailable")
	}
	return validatedProtectedStdioEnvironment(agent, values)
}

// Protected children use the same parent baseline as scoped children. Their
// execution destination and credentials must come from the bound definition.
func protectedStdioParentEnvironment(parent []string) []string {
	result := make([]string, 0, len(parent))
	for _, pair := range parent {
		key, _, ok := strings.Cut(pair, "=")
		if ok && scopedRuntimeEnvironmentKey(key) {
			result = append(result, pair)
		}
	}
	return result
}

func mergeProtectedStdioEnvironment(environment []string, values map[string]string) []string {
	result := make([]string, 0, len(environment)+len(values))
	for _, pair := range environment {
		key, _, _ := strings.Cut(pair, "=")
		if _, protected := values[key]; !protected {
			result = append(result, pair)
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		result = append(result, key+"="+values[key])
	}
	return result
}

func protectedStdioSecretValues(values map[string]string) []string {
	secrets := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" {
			secrets = append(secrets, value)
		}
	}
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
	return secrets
}

func protectedStdioError(err error, protected bool) error {
	if err == nil || !protected {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	// Child diagnostics and RPC errors may echo environment values. Do not retain
	// an unsafe wrapped cause after crossing the protected execution boundary.
	return errors.New("protected MCP stdio operation failed")
}

func redactProtectedStdioOutput(result map[string]any, err error, protected bool, values []string) (map[string]any, error) {
	if !protected {
		return result, err
	}
	if result != nil {
		result = receiptredaction.Values(result, values).(map[string]any)
	}
	return result, protectedStdioError(err, true)
}
