package mcpclient

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

// remoteHTTPClient keeps credentials on the configured origin while preserving
// stricter caller redirect policies and the caller's timeout and transport.
func remoteHTTPClient(client *http.Client) *http.Client {
	guarded := *client
	previous := client.CheckRedirect
	guarded.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 || !sameRemoteOrigin(via[0].URL, req.URL) {
			return errors.New("remote MCP redirect must remain on its configured origin")
		}
		if previous != nil {
			return previous(req, via)
		}
		if len(via) >= 10 {
			return errors.New("remote MCP stopped after 10 redirects")
		}
		return nil
	}
	return &guarded
}

func sameRemoteOrigin(source, target *url.URL) bool {
	if source == nil || target == nil || target.User != nil ||
		(source.Scheme != "http" && source.Scheme != "https") ||
		!strings.EqualFold(source.Scheme, target.Scheme) ||
		!strings.EqualFold(source.Hostname(), target.Hostname()) {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return port(source) == port(target)
}

func resolvedRemoteHeaders(agent supervisor.Agent, frozen bool) (map[string]string, error) {
	resolved := make(map[string]string, len(agent.Headers))
	for key, value := range agent.Headers {
		if !frozen && !agent.AdminAttached {
			missing := false
			value = os.Expand(value, func(name string) string {
				v, found := os.LookupEnv(name)
				if !found || v == "" {
					missing = true
				}
				return v
			})
			if missing {
				return nil, errors.New("remote MCP header references an unavailable environment variable")
			}
		}
		resolved[key] = value
	}
	return resolved, nil
}

func remoteHeaderSecrets(headers map[string]string) []string {
	var values []string
	for key, value := range headers {
		if value == "" {
			continue
		}
		values = append(values, value)
		if strings.EqualFold(key, "Authorization") || strings.EqualFold(key, "Proxy-Authorization") {
			trimmed := strings.TrimSpace(value)
			if at := strings.IndexAny(trimmed, " \t"); at >= 0 {
				if credential := strings.TrimSpace(trimmed[at+1:]); credential != "" {
					values = append(values, credential)
				}
			}
		}
	}
	return values
}

type redactedRemoteError struct {
	cause   error
	message string
}

func (e *redactedRemoteError) Error() string { return e.message }
func (e *redactedRemoteError) Unwrap() error { return e.cause }

func redactRemoteOutput(result map[string]any, err error, values []string) (map[string]any, error) {
	if len(values) == 0 {
		return result, err
	}
	if result != nil {
		result = receiptredaction.Values(result, values).(map[string]any)
	}
	if err != nil {
		message := receiptredaction.Values(err.Error(), values).(string)
		if message != err.Error() {
			err = &redactedRemoteError{cause: err, message: message}
		}
	}
	return result, err
}

// Use the exact session snapshot, including separately stored protected headers,
// for both first calls and subsequent calls through a cached session.
func remoteSessionSecretValues(session any, agent supervisor.Agent, frozen bool) ([]string, error) {
	var values []string
	switch typed := session.(type) {
	case *streamableSession:
		agent, frozen = typed.agent, typed.frozenHeaders
		values = append(values, typed.protectedValues...)
	case *legacySSESession:
		agent, frozen = typed.agent, typed.frozenHeaders
		values = append(values, typed.protectedValues...)
	case *agentMemoryRESTSession:
		agent, frozen = typed.agent, typed.frozenHeaders
		values = append(values, typed.protectedValues...)
	}
	headers, err := resolvedRemoteHeaders(agent, frozen)
	if err != nil {
		return nil, err
	}
	return append(values, remoteHeaderSecrets(headers)...), nil
}
