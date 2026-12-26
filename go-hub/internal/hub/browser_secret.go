package hub

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// A node without the vault may ask the writer for a password for its own
// browser, under one rule: the secret has a site, and bezbrowser types it only
// while the tab shows that site (its expectedHosts argument). Every other child
// MCP, tool and field keeps the refusal.

const browserSecretChildRef = "bezbrowser"

// browserSecretFields are the only arguments that take a password.
var browserSecretFields = map[string]string{"browser_login": "password", "browser_type": "text"}

var errBrowserSecretNoSite = errors.New("this secret has no site, so a browser cannot check where it would type it. Save it again with secret_request and its site in scope, for example [\"example.com\"]")

// browserSecretKey returns the argument that takes a password in this tool and
// the secret placed there, or "" when the call asks for none.
func browserSecretKey(tool string, args map[string]any) (field, key string) {
	field = browserSecretFields[tool]
	placeholder, _ := args[field].(map[string]any)
	if field == "" || len(placeholder) != 1 {
		return field, ""
	}
	key, _ = placeholder["$secret"].(string)
	if marked, isMark := markReferenceKey(key); isMark {
		key = marked
	}
	return field, strings.TrimSpace(key)
}

func browserSecretTarget(parent string) string { return "mcp:" + parent + ":" + browserSecretChildRef }

// browserSecretAllowed is the writer's rule for a node that asks for one.
func browserSecretAllowed(input nodeSecretResolveRequest) bool {
	_, key := browserSecretKey(input.Tool, input.Args)
	return input.Child == browserSecretTarget(input.Target) && key != "" && key == input.Ref
}

// explainBrowserSecret names the secret in the refusal only when the caller
// wrote a mark: an explicit reference may be a password typed there by mistake.
func explainBrowserSecret(markKey string, err error) error {
	if markKey != "" && errors.Is(err, errBrowserSecretNoSite) {
		return fmt.Errorf("<secret:%s>: %w", markKey, err)
	}
	return err
}

// substituteBrowserSecret fills in the password of a browser call on this node
// with the writer's value and the sites it may be typed on. A caller's own list
// of sites is replaced. Any other placeholder must resolve on this node.
func (s *Server) substituteBrowserSecret(r *http.Request, target, tool string, args map[string]any) (map[string]any, []string, error) {
	field, key := browserSecretKey(tool, args)
	s.mu.Lock()
	child, exposed := s.exposedAgentByIDLocked(target)
	s.mu.Unlock()
	parent := firstString(child.Meta, "parent_server_id")
	if key == "" || !exposed || !isChildMCPAgent(child) || firstString(child.Meta, "child_ref") != browserSecretChildRef || target != browserSecretTarget(parent) {
		return nil, nil, ErrSecretNotFound
	}
	rest := cloneMap(args)
	delete(rest, field)
	filled, values, err := s.substituteSecretArgsForRequest(r, rest)
	if err != nil {
		return nil, nil, err
	}
	value, scopes, err := s.askNodeWriterSecret(r, nodeSecretResolveRequest{Target: parent, Ref: key, Args: args, Child: target, Tool: tool})
	if err != nil {
		return nil, nil, err
	}
	hosts := hostScopes(scopes)
	if len(hosts) == 0 {
		return nil, nil, errBrowserSecretNoSite
	}
	// The page can be read back later by a call that carries no secret, and
	// this node cannot recognise the value from its own vault.
	s.typedSecrets.remember(value, s.now())
	requestVaultUses(r).nameEcho(value, key)
	filled[field] = value
	sites := make([]any, len(hosts))
	for i, host := range hosts {
		sites[i] = host
	}
	filled["expectedHosts"] = sites
	return filled, append(values, value), nil
}

const (
	typedSecretTTL   = 24 * time.Hour
	typedSecretLimit = 512
)

// typedSecrets keeps, in memory only, the values this node typed for the
// writer, so that later output hides them.
type typedSecrets struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (m *typedSecrets) remember(value string, now time.Time) {
	if value == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.until == nil {
		m.until = map[string]time.Time{}
	}
	m.until[value] = now.Add(typedSecretTTL)
	for len(m.until) > typedSecretLimit {
		oldest := ""
		for known, until := range m.until {
			if oldest == "" || until.Before(m.until[oldest]) {
				oldest = known
			}
		}
		delete(m.until, oldest)
	}
}

func (m *typedSecrets) values(now time.Time) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var live []string
	for value, until := range m.until {
		if now.Before(until) {
			live = append(live, value)
		} else {
			delete(m.until, value)
		}
	}
	sort.Strings(live)
	return live
}
