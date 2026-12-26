package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// browserSecretRefusal tells a refusal of the browser rule, which the caller
// should read, from a secret that is simply not there.
func browserSecretRefusal(err error) bool {
	return errors.Is(err, errBrowserSecretNoSite) || errors.Is(err, errTypedSecretNotKept)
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
	if err := s.keepTypedSecret(value); err != nil {
		return nil, nil, err
	}
	requestVaultUses(r).nameEcho(value, key)
	filled[field] = value
	sites := make([]any, len(hosts))
	for i, host := range hosts {
		sites[i] = host
	}
	filled["expectedHosts"] = sites
	return filled, append(values, value), nil
}

// typedSecretLimit is the memory ceiling, far above the number of passwords a
// node types and well inside the budget of an output mask.
const typedSecretLimit = 2048

// typedSecrets keeps the values this node typed for the writer, so that later
// output hides them: an open page may show the value for as long as its tab
// lives, also after a restart of the hub.
type typedSecrets struct {
	mu         sync.Mutex
	saving     sync.Mutex
	order      []string // oldest first
	unreadable error    // why the values of the previous run could not be read
}

// remember reports whether the value is kept. A full memory refuses a new one:
// dropping an old value would unmask a page that may still show it.
func (m *typedSecrets) remember(value string) (kept bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if value == "" || slices.Contains(m.order, value) {
		return true
	}
	if len(m.order) >= typedSecretLimit {
		return false
	}
	m.order = append(m.order, value)
	return true
}

var errTypedSecretNotKept = errors.New("the password was not typed: this node could not keep it hidden in later output")

// keepTypedSecret makes sure the value stays masked before it is typed.
func (s *Server) keepTypedSecret(value string) error {
	file := s.typedSecretsFile()
	if s.typedSecrets.unreadable != nil {
		return fmt.Errorf("%w. Its list %s cannot be read; close the browser tabs that hold passwords, move the file away and restart the node", errTypedSecretNotKept, file)
	}
	if !s.typedSecrets.remember(value) {
		return fmt.Errorf("%w. Its list %s is full (%d); close the browser tabs that hold passwords, move the file away and restart the node", errTypedSecretNotKept, file, typedSecretLimit)
	}
	if err := s.saveTypedSecrets(); err != nil {
		log.Printf("SECURITY a password for the browser was refused, its mask could not be saved: %v", err)
		return fmt.Errorf("%w. Its list %s cannot be written; check the disk and the rights of that folder", errTypedSecretNotKept, file)
	}
	return nil
}

const typedSecretNamespace = "typed-browser-secrets"

func (s *Server) typedSecretsFile() string {
	return filepath.Join(s.cfg.ConfigDir, "typed-browser-secrets.sealed")
}

// saveTypedSecrets seals the values with the node's own store key, as receipts
// seal theirs.
func (s *Server) saveTypedSecrets() error {
	s.typedSecrets.saving.Lock()
	defer s.typedSecrets.saving.Unlock()
	plain, err := json.Marshal(s.typedSecrets.values())
	if err != nil {
		return err
	}
	sealed, err := s.sealLocalPendingValue(typedSecretNamespace, "v1", plain)
	if err != nil {
		return err
	}
	return writeSecretFileAtomic(s.typedSecretsFile(), sealed)
}

// loadTypedSecrets runs once at start, before any request.
func (s *Server) loadTypedSecrets() error {
	sealed, err := os.ReadFile(s.typedSecretsFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	plain, err := s.openLocalPendingValue(typedSecretNamespace, "v1", sealed)
	if err != nil {
		return err
	}
	var values []string
	if err := json.Unmarshal(plain, &values); err != nil {
		return err
	}
	for _, value := range values {
		s.typedSecrets.remember(value)
	}
	return nil
}

func (m *typedSecrets) values() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.order)
}
