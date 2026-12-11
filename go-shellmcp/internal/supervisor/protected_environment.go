package supervisor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/oauth"
)

// ProtectedEnvironmentBinding describes the credential consumer using only
// declared configuration. Display names, enablement and the opaque record ID
// are deliberately excluded so ordinary lifecycle changes retain credentials.
func ProtectedEnvironmentBinding(agent Agent) (string, error) {
	if agent.Ref == "" || agent.Transport != "stdio" || !filepath.IsAbs(agent.Command) || agent.URL != "" || len(agent.Headers) > 0 || agent.HeaderCredential != "" || agent.OAuth != nil {
		return "", errors.New("protected environment requires an absolute stdio command without remote authentication")
	}
	if agent.Cwd != "" && !filepath.IsAbs(agent.Cwd) {
		return "", errors.New("protected environment requires an absolute working directory")
	}
	if len(agent.Env) > 0 {
		if err := oauth.ValidateEnvironment(agent.Env); err != nil {
			return "", errors.New("invalid public MCP environment")
		}
	}
	for _, value := range agent.Env {
		if strings.Contains(value, "$") {
			return "", errors.New("protected environment requires literal public environment values")
		}
	}
	if len(agent.Env) == 0 {
		agent.Env = nil
	}
	if len(agent.Args) == 0 {
		agent.Args = nil
	}
	if len(agent.ToolAllowlist) == 0 {
		agent.ToolAllowlist = nil
	}
	definition := struct {
		Ref, Owner, Command, Cwd, User, Transport, Protocol, Connection, Adapter string
		Args, Tools                                                              []string
		Env                                                                      map[string]string
	}{agent.Ref, agent.OwnerProfileID, agent.Command, agent.Cwd, agent.User, agent.Transport, agent.ProtocolVersion, agent.ConnectionMode, agent.ProtocolAdapter, agent.Args, agent.ToolAllowlist, agent.Env}
	data, err := json.Marshal(definition)
	if err != nil {
		return "", errors.New("invalid protected environment definition")
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

// ValidateProtectedEnvironment never expands values or mutates a definition.
// A public and protected variable cannot compete for the same environment key.
func ValidateProtectedEnvironment(agent Agent, values map[string]string) error {
	if _, err := ProtectedEnvironmentBinding(agent); err != nil {
		return err
	}
	if err := oauth.ValidateEnvironment(values); err != nil {
		return err
	}
	seen := make(map[string]bool, len(agent.Env)+len(values))
	for name := range agent.Env {
		key := strings.ToUpper(name)
		if seen[key] {
			return errors.New("duplicate public environment name")
		}
		seen[key] = true
	}
	for name := range values {
		key := strings.ToUpper(name)
		if seen[key] {
			return errors.New("protected environment name conflicts with the configured environment")
		}
		seen[key] = true
	}
	return nil
}
