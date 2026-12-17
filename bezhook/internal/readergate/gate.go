package readergate

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	plugin "github.com/fatedier/frp/pkg/plugin/server"
	"github.com/megamen32/gptadmin/bezhook/publisher/lease"
)

func label(key string) (string, bool) {
	if len(key) != 64 || strings.ToLower(key) != key {
		return "", false
	}
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return "", false
	}
	h := sha256.Sum256(raw)
	return "u-" + hex.EncodeToString(h[:16]), true
}
func allowLogin(c plugin.LoginContent) bool {
	_, ok := label(c.Metas["reader_key"])
	return ok && c.User == "" && c.PoolCount >= 0 && c.PoolCount <= 1
}
func allowProxy(c plugin.NewProxyContent) bool {
	name, ok := label(c.User.Metas["reader_key"])
	return ok && proxyFor(c, name)
}
func proxyFor(c plugin.NewProxyContent, name string) bool {
	p := c.NewProxy
	return c.User.User == "" && len(c.User.RunID) == 64 &&
		p.ProxyType == "http" && p.ProxyName == "reader-"+name && p.SubDomain == name &&
		len(p.CustomDomains) == 0 && p.Group == "" && p.GroupKey == "" && p.RemotePort == 0 &&
		len(p.Locations) == 0 && p.HTTPUser == "" && p.HTTPPwd == "" && p.RouteByHTTPUser == ""
}

type namedSession struct {
	identity, name string
	ttl            time.Duration
	deadline       time.Time
}

const pendingLifetime = 5 * time.Minute

// New creates an isolated FRPS plugin. Randomness is supplied by the caller.
func New(bandwidth string, randomness io.Reader) http.Handler {
	return NewWithClock(bandwidth, randomness, time.Now, nil)
}

// NewWithClock supplies the clock and configured reserved names at the boundary.
func NewWithClock(bandwidth string, randomness io.Reader, clock func() time.Time, reserved map[string]bool) http.Handler {
	return NewWithState(bandwidth, randomness, clock, reserved, nil, nil)
}

// NewWithState restores hashed grants and persists each mutation before acknowledging it.
func NewWithState(bandwidth string, randomness io.Reader, clock func() time.Time, reserved map[string]bool, initial map[string]lease.Grant, save func(map[string]lease.Grant) error) http.Handler {
	var mu sync.Mutex
	grants := map[string]lease.Grant{}
	for name, grant := range initial {
		grants[name] = grant
	}
	sessions := map[string]namedSession{}
	failed := false
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reject := func() {
			_ = json.NewEncoder(w).Encode(plugin.Response{Reject: true, RejectReason: "reader policy rejected"})
		}
		if r.Method != "POST" {
			reject()
			return
		}
		var req struct {
			Version string          `json:"version"`
			Op      string          `json:"op"`
			Content json.RawMessage `json:"content"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 65536)
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Version != "0.1.0" {
			reject()
			return
		}
		mu.Lock()
		defer mu.Unlock()
		now := clock()
		for run, session := range sessions {
			if !now.Before(session.deadline) {
				delete(sessions, run)
			}
		}
		for name, grant := range grants {
			if !now.Before(grant.Expires) {
				delete(grants, name)
				delete(sessions, grant.RunID)
			}
		}
		persist := func(next map[string]lease.Grant) bool {
			if failed {
				return false
			}
			if save != nil && save(next) != nil {
				failed = true
				return false
			}
			return true
		}
		switch req.Op {
		case "Login":
			var c plugin.LoginContent
			if json.Unmarshal(req.Content, &c) != nil || !allowLogin(c) {
				reject()
				return
			}
			name := c.Metas["reader_name"]
			var ttl time.Duration
			if name != "" {
				var err error
				ttl, err = time.ParseDuration(c.Metas["reader_ttl"])
				if err != nil || ttl <= 0 || ttl > 72*time.Hour {
					reject()
					return
				}
			} else if c.Metas["reader_ttl"] != "" {
				reject()
				return
			}
			delete(c.Metas, "reader_expires")
			var cap [32]byte
			if _, err := io.ReadFull(randomness, cap[:]); err != nil {
				reject()
				return
			}
			c.RunID = hex.EncodeToString(cap[:])
			if name != "" {
				identity, _ := label(c.Metas["reader_key"])
				if _, exists := sessions[runReference(c.RunID)]; exists {
					reject()
					return
				}
				sessions[runReference(c.RunID)] = namedSession{identity: identity, name: name, ttl: ttl, deadline: now.Add(pendingLifetime)}
			}
			_ = json.NewEncoder(w).Encode(plugin.Response{Content: c})
		case "NewProxy":
			var c plugin.NewProxyContent
			if json.Unmarshal(req.Content, &c) != nil {
				reject()
				return
			}
			name := c.User.Metas["reader_name"]
			if name != "" {
				run := runReference(c.User.RunID)
				s, ok := sessions[run]
				identity, valid := label(c.User.Metas["reader_key"])
				ttl, err := time.ParseDuration(c.User.Metas["reader_ttl"])
				if !failed && valid && c.User.User == "" && len(c.User.RunID) == 64 && err == nil && ttl > 0 && ttl <= 72*time.Hour && proxyFor(c, name) && lease.Active(grants[name], name, identity, run, now) {
					c.NewProxy.BandwidthLimit = bandwidth
					c.NewProxy.BandwidthLimitMode = "server"
					_ = json.NewEncoder(w).Encode(plugin.Response{Content: c})
					return
				}
				if !ok || !valid || s.identity != identity || s.name != name || err != nil || s.ttl != ttl || !proxyFor(c, name) {
					if ok && valid && s.identity == identity && s.name == name && !lease.Active(grants[name], name, identity, run, now) {
						delete(sessions, run)
					}
					reject()
					return
				}
				grant, ok := lease.Claim(grants, name, identity, run, ttl, now, reserved)
				if !ok {
					if !lease.Active(grants[name], name, identity, run, now) {
						delete(sessions, run)
					}
					reject()
					return
				}
				next := copyGrants(grants)
				next[name] = grant
				if !persist(next) {
					reject()
					return
				}
				grants = next
				s.deadline = grant.Expires
				sessions[run] = s
			} else if !allowProxy(c) {
				reject()
				return
			}
			c.NewProxy.BandwidthLimit = bandwidth
			c.NewProxy.BandwidthLimitMode = "server"
			_ = json.NewEncoder(w).Encode(plugin.Response{Content: c})
		case "CloseProxy":
			var c plugin.CloseProxyContent
			if json.Unmarshal(req.Content, &c) != nil {
				reject()
				return
			}
			name := c.User.Metas["reader_name"]
			if failed && name != "" {
				reject()
				return
			}
			identity, ok := label(c.User.Metas["reader_key"])
			run := runReference(c.User.RunID)
			if name != "" && ok && c.User.User == "" && c.ProxyName == "reader-"+name && lease.Active(grants[name], name, identity, run, now) {
				next := copyGrants(grants)
				delete(next, name)
				if !persist(next) {
					reject()
					return
				}
				grants = next
				delete(sessions, run)
			}
			_ = json.NewEncoder(w).Encode(plugin.Response{Unchange: true})
		case "NewWorkConn":
			var c plugin.NewWorkConnContent
			if json.Unmarshal(req.Content, &c) != nil || (failed && c.User.Metas["reader_name"] != "") || !activeUser(c.User, grants, now) {
				reject()
				return
			}
			_ = json.NewEncoder(w).Encode(plugin.Response{Unchange: true})
		case "NewUserConn":
			var c plugin.NewUserConnContent
			if json.Unmarshal(req.Content, &c) != nil || (failed && c.User.Metas["reader_name"] != "") || !activeUser(c.User, grants, now) {
				reject()
				return
			}
			name := c.User.Metas["reader_name"]
			if name == "" {
				name, _ = label(c.User.Metas["reader_key"])
			}
			if c.ProxyName != "reader-"+name || c.ProxyType != "http" {
				reject()
				return
			}
			if c.User.Metas["reader_name"] != "" {
				c.User.Metas["reader_expires"] = grants[name].Expires.UTC().Format(time.RFC3339Nano)
			} else {
				delete(c.User.Metas, "reader_expires")
			}
			_ = json.NewEncoder(w).Encode(plugin.Response{Content: c})
		default:
			reject()
		}
	})
}
func activeUser(user plugin.UserInfo, grants map[string]lease.Grant, now time.Time) bool {
	identity, ok := label(user.Metas["reader_key"])
	if !ok || user.User != "" || len(user.RunID) != 64 {
		return false
	}
	name := user.Metas["reader_name"]
	return name == "" || lease.Active(grants[name], name, identity, runReference(user.RunID), now)
}

func runReference(run string) string {
	h := sha256.Sum256([]byte(run))
	return hex.EncodeToString(h[:])
}
func copyGrants(grants map[string]lease.Grant) map[string]lease.Grant {
	next := make(map[string]lease.Grant, len(grants))
	for name, grant := range grants {
		next[name] = grant
	}
	return next
}
func Secure(bandwidth string) http.Handler { return New(bandwidth, rand.Reader) }
