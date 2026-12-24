// Package publisher implements the public exposure grant lifecycle.
package publisher

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/bezhook/publisher/lifecycle"
)

const ToolName = "expose_service"
const maxTTL = 86400

func ToolDefinition() map[string]any {
	return map[string]any{"name": ToolName,
		"description": "Get a working HTTPS URL for a service listening on any fleet host (like code-server port forwarding) and open it from any browser. create {target:'node-100', port:3000} returns url; private (default true) needs one Hub admin login, then a persistent per-exposure cookie; private:false is open to anyone with the URL. list and revoke {id} manage exposures. Expires after ttl_seconds (default 3600, max 86400).",
		"inputSchema": map[string]any{"type": "object", "required": []string{"action"}, "properties": map[string]any{
			"action":      map[string]any{"type": "string", "enum": []string{"create", "list", "revoke"}},
			"target":      map[string]any{"type": "string", "description": "Fleet host, e.g. node-100 or shell:node-100."},
			"port":        map[string]any{"type": "integer", "minimum": 1, "maximum": 65535},
			"host":        map[string]any{"type": "string", "description": "Loopback address on that host where the service listens; default 127.0.0.1. Only the host's own loopback addresses are allowed (127.0.0.0/8, ::1, localhost)."},
			"private":     map[string]any{"type": "boolean", "description": "Default true: require Hub admin login once per browser. false: open to everyone."},
			"name":        map[string]any{"type": "string"},
			"id":          map[string]any{"type": "string"},
			"ttl_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": maxTTL},
			"base_domain": map[string]any{"type": "string", "description": "Wildcard domain for exposure URLs; pass once, it is stored fleet-wide (replicated)."},
		}},
	}
}

// StandaloneToolDefinition is the same tool for a BezHook that runs without a
// Server: it publishes this computer only and cannot sign visitors in.
func StandaloneToolDefinition() map[string]any {
	tool := ToolDefinition()
	tool["description"] = "Get a working public HTTPS URL for a service listening on this computer. create {port:3000, private:false} returns url; anyone with the URL can open it, so ask the user before publishing anything that is not meant for everyone. Links that ask visitors to sign in need Bez Hands. list and revoke {id} manage the links of this computer, including those opened by the bezhook command. A link ends at ttl_seconds (default 3600, max 86400), on revoke, or when this server stops."
	properties := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
	delete(properties, "base_domain")
	describe := func(name, text string) { properties[name].(map[string]any)["description"] = text }
	describe("target", "Leave out: always this computer.")
	describe("private", "Must be false here: this server has no visitor sign-in, and without private:false nothing is published.")
	describe("name", "Optional free name for the address, for example myapp. Only the built-in gateway honours it.")
	return tool
}

type Grant struct {
	ID      string `json:"id"`
	Owner   string `json:"owner"`
	Target  string `json:"target"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Name    string `json:"name,omitempty"`
	Private bool   `json:"private"`
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
	Revoked bool   `json:"revoked,omitempty"`
	// Adapter carries the link through another provider; empty means the
	// publisher's own gateway. Address is the hostname that provider assigned.
	Adapter string `json:"adapter,omitempty"`
	Address string `json:"address,omitempty"`
	Opener  string `json:"opener,omitempty"`
}

type State struct {
	Key        []byte           `json:"key"`
	Grants     map[string]Grant `json:"grants"`
	BaseDomain string           `json:"base_domain,omitempty"`
}

func (g Grant) Label() string {
	node := strings.TrimPrefix(g.Target, "shell:")
	slug := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, strings.ToLower(node))
	if len(slug) > 28 {
		slug = slug[:28]
	}
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "node"
	}
	return fmt.Sprintf("%d-%s-%s", g.Port, slug, g.ID)
}

func Visible(g Grant, owner string, now int64) bool {
	return lifecycle.Matches(grantLifecycle(g), lifecycle.Grant{Name: g.ID, Owner: owner}, time.Unix(now, 0), true)
}

func grantLifecycle(g Grant) lifecycle.Grant {
	return lifecycle.Grant{Name: g.ID, Owner: g.Owner, Expires: time.Unix(g.Expires, 0), Revoked: g.Revoked}
}

func Live(g Grant, now int64) bool { return lifecycle.Live(grantLifecycle(g), time.Unix(now, 0)) }

// Insert never changes its input, including when an identifier already exists.
func Insert(st State, g Grant, base string, now int64) (State, bool) {
	existing, exists := st.Grants[g.ID]
	if lifecycle.Claim(grantLifecycle(existing), grantLifecycle(g), exists, time.Unix(now, 0), true) != lifecycle.New {
		return st, false
	}
	st.Grants = maps.Clone(st.Grants)
	if st.Grants == nil {
		st.Grants = make(map[string]Grant)
	}
	for k, old := range st.Grants {
		if old.Expires < now-86400 {
			delete(st.Grants, k)
		}
	}
	st.Grants[g.ID] = g
	if base != "" {
		st.BaseDomain = base
	}
	return st, true
}

func Revoke(st State, id, owner string) (State, bool) {
	g, ok := st.Grants[id]
	if !ok || !lifecycle.Matches(grantLifecycle(g), lifecycle.Grant{Name: g.ID, Owner: owner}, time.Time{}, false) {
		return st, false
	}
	st.Grants = maps.Clone(st.Grants)
	g.Revoked = true
	st.Grants[id] = g
	return st, true
}

// Placed records the address an adapter assigned to a grant that is still there.
func Placed(st State, g Grant) State {
	if old, ok := st.Grants[g.ID]; ok && !old.Revoked {
		st.Grants = maps.Clone(st.Grants)
		old.Address, old.Opener = g.Address, g.Opener
		st.Grants[g.ID] = old
	}
	return st
}

func NormalizeDomain(v string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(v), "."))
}

func DestinationRefusal(host string) string {
	if host == "" || strings.EqualFold(host, "localhost") {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return ""
	}
	return "host must be a loopback address of the target (127.0.0.0/8, ::1 or localhost); other destinations are not allowed"
}

func DiscoveryQuery(query string) bool {
	switch strings.ToLower(strings.TrimSpace(query)) {
	case "expose", "expose service", "open port", "port forward", "service url", "web preview":
		return true
	}
	return false
}

// Origin is the public origin of a link, without a trailing slash.
func (g Grant) Origin(scheme, base string) string {
	if g.Address != "" {
		return "https://" + g.Address
	}
	return scheme + "://" + g.Label() + "." + base
}

func Receipt(g Grant, scheme, base string) map[string]any {
	link := g.Origin(scheme, base) + "/"
	next := "Open the url in a browser."
	if g.Private {
		next = "Open the url in a browser; the first visit asks for the Hub admin login, later visits keep a cookie until expiry."
	}
	receipt := map[string]any{"id": g.ID, "url": link, "target": g.Target, "host": g.Host, "port": g.Port, "name": g.Name,
		"private": g.Private, "expires_at": time.Unix(g.Expires, 0).UTC(), "next_step": next}
	if g.Adapter != "" {
		receipt["adapter"] = g.Adapter
		if g.Address == "" {
			delete(receipt, "url")
			receipt["next_step"] = "The adapter has not assigned an address yet. Call list again in a few seconds."
		}
	}
	return receipt
}

type request struct {
	Action     string `json:"action"`
	Target     string `json:"target"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Name       string `json:"name"`
	ID         string `json:"id"`
	Private    *bool  `json:"private"`
	TTL        int64  `json:"ttl_seconds"`
	BaseDomain string `json:"base_domain"`
}

// Adapters are supplied by the host; authorization occurs before persistence.
type Adapters struct {
	Owner         string
	Now           time.Time
	BaseDomain    string
	Scheme        string
	NewID         func() string
	CanonicalNode func(string) string
	View          func() (State, error)
	Update        func(func(*State) error) error
	Authorize     func(target string, args map[string]any) (map[string]any, int)
	Available     func(target string) bool
	Audit         func(string, map[string]any)
	Stop          func(string)
	Failure       func(string, int) (map[string]any, int)

	// The rest is optional. Open starts a link that needs its own transport and
	// returns the grant with the assigned address; the link is withdrawn when it
	// fails. Adapter names that transport for one target.
	Adapter func(target string) string
	Open    func(Grant) (Grant, error)
	// PrivateRefusal explains why this publisher cannot sign visitors in. A
	// private link is then refused, never downgraded to a public one.
	PrivateRefusal string
	Destination    func(host string) string
	MaxTTL         int64
}

func Dispatch(args map[string]any, a Adapters) (map[string]any, int) {
	fail := a.Failure
	raw, err := json.Marshal(args)
	var req request
	if err != nil || json.Unmarshal(raw, &req) != nil {
		return fail("invalid expose_service arguments", http.StatusBadRequest)
	}
	switch req.Action {
	case "list":
		state, err := a.View()
		if err != nil {
			return fail("expose storage unavailable", http.StatusServiceUnavailable)
		}
		base := a.BaseDomain
		if state.BaseDomain != "" {
			base = state.BaseDomain
		}
		out := []map[string]any{}
		for _, g := range state.Grants {
			if Visible(g, a.Owner, a.Now.Unix()) {
				out = append(out, Receipt(g, a.Scheme, base))
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i]["id"].(string) < out[j]["id"].(string) })
		return map[string]any{"exposures": out}, http.StatusOK
	case "revoke":
		if req.ID == "" {
			return fail("id is required", http.StatusBadRequest)
		}
		revoked := false
		err := a.Update(func(st *State) error { *st, revoked = Revoke(*st, req.ID, a.Owner); return nil })
		if err != nil {
			return fail("expose storage unavailable", http.StatusServiceUnavailable)
		}
		if !revoked {
			return fail("exposure not found", http.StatusNotFound)
		}
		a.Stop(req.ID)
		a.Audit("expose_service.revoke", map[string]any{"id": req.ID, "owner": a.Owner})
		return map[string]any{"id": req.ID, "status": "revoked"}, http.StatusOK
	case "create":
	default:
		return fail("unknown expose_service action", http.StatusBadRequest)
	}
	bd := NormalizeDomain(req.BaseDomain)
	if bd != "" && (strings.ContainsAny(bd, "/\\:@ ?#") || !strings.Contains(bd, ".")) {
		return fail("invalid base_domain", http.StatusBadRequest)
	}
	base := bd
	if base == "" {
		base = a.BaseDomain
	}
	node := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(req.Target), "shell:"), "file:")
	target, adapter := "shell:"+node, ""
	if a.Adapter != nil {
		adapter = a.Adapter(target)
	}
	if base == "" && adapter == "" {
		return fail("pass base_domain once (a wildcard-DNS/TLS domain routing *.<domain> to the Hub; it is stored fleet-wide) or set GPTADMIN_EXPOSE_BASE_DOMAIN to a wildcard-DNS/TLS domain that routes *.<domain> to this Hub", http.StatusServiceUnavailable)
	}
	if node == "" || node != a.CanonicalNode(node) || strings.ContainsAny(node, "/\\:") {
		return fail("target must be a fleet host such as node-100", http.StatusBadRequest)
	}
	if req.Port < 1 || req.Port > 65535 {
		return fail("port must be 1-65535", http.StatusBadRequest)
	}
	host := strings.TrimSpace(req.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	if strings.ContainsAny(host, "/\\@? #") {
		return fail("invalid host", http.StatusBadRequest)
	}
	refuse := a.Destination
	if refuse == nil {
		refuse = DestinationRefusal
	}
	if refusal := refuse(host); refusal != "" {
		return fail(refusal, http.StatusForbidden)
	}
	if req.TTL == 0 {
		req.TTL = 3600
	}
	limit := a.MaxTTL
	if limit == 0 {
		limit = maxTTL
	}
	if req.TTL < 1 || req.TTL > limit {
		return fail(fmt.Sprintf("ttl_seconds must be 1-%d", limit), http.StatusBadRequest)
	}
	private := req.Private == nil || *req.Private
	if private && a.PrivateRefusal != "" {
		return fail(a.PrivateRefusal, http.StatusForbidden)
	}
	callArgs := map[string]any{"action": "create", "port": req.Port, "host": host}
	if response, status := a.Authorize(target, callArgs); status != 0 {
		return response, status
	}
	if !a.Available(target) {
		return fail("host "+node+" has no live node connection", http.StatusBadGateway)
	}
	g := Grant{Adapter: adapter, ID: a.NewID(), Owner: a.Owner, Target: target, Host: host, Port: req.Port, Name: req.Name, Private: private, Created: a.Now.Unix(), Expires: a.Now.Add(time.Duration(req.TTL) * time.Second).Unix()}
	if len(g.Label()) > 63 {
		return fail("host name too long for a DNS label", http.StatusBadRequest)
	}
	inserted := false
	err = a.Update(func(st *State) error {
		storeBase := bd
		if storeBase == "" && st.BaseDomain == "" {
			storeBase = base
		}
		*st, inserted = Insert(*st, g, storeBase, a.Now.Unix())
		if inserted && st.BaseDomain != "" {
			base = st.BaseDomain
		}
		return nil
	})
	if err != nil {
		return fail("expose storage unavailable", http.StatusServiceUnavailable)
	}
	if !inserted {
		return fail("exposure identifier collision", http.StatusConflict)
	}
	if a.Open != nil && g.Adapter != "" {
		opened, err := a.Open(g)
		if err == nil {
			err = a.Update(func(st *State) error {
				if !Live(st.Grants[g.ID], a.Now.Unix()) {
					return errors.New("it was revoked while it was opening")
				}
				*st = Placed(*st, opened)
				return nil
			})
		}
		if err != nil {
			a.Stop(g.ID)
			_ = a.Update(func(st *State) error { *st, _ = Revoke(*st, g.ID, a.Owner); return nil })
			return fail("the link was not opened: "+err.Error(), http.StatusBadGateway)
		}
		g = opened
	}
	a.Audit("expose_service.create", map[string]any{"id": g.ID, "owner": a.Owner, "target": target, "host": host, "port": req.Port, "private": private, "expires": g.Expires})
	return Receipt(g, a.Scheme, base), http.StatusOK
}
