// Package lease contains the pure decisions for named reader leases.
package lease

import (
	"regexp"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/bezhook/publisher/lifecycle"
)

type Grant struct {
	Name     string    `json:"name"`
	Identity string    `json:"identity"`
	RunID    string    `json:"run_id"`
	Expires  time.Time `json:"expires"`
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func ValidName(name string, reserved map[string]bool) bool {
	if name != strings.ToLower(name) || !dnsLabel.MatchString(name) || strings.HasPrefix(name, "u-") || lifecycle.ReservedServerLabel(name) || reserved[name] {
		return false
	}
	switch name {
	case "admin", "api", "www", "server", "gateway", "frp", "frps", "localhost", "root", "mail", "smtp", "ftp", "ssh", "ns", "ns1", "ns2", "status", "health", "metrics":
		return false
	}
	return true
}

// Claim creates one grant or returns the unchanged grant for the exact run.
func Claim(grants map[string]Grant, name, identity, run string, ttl time.Duration, now time.Time, reserved map[string]bool) (Grant, bool) {
	if !ValidName(name, reserved) || identity == "" || run == "" || ttl <= 0 || ttl > 72*time.Hour {
		return Grant{}, false
	}
	for _, g := range grants {
		decision := lifecycle.Claim(asLifecycle(g), lifecycle.Grant{Name: name, Owner: identity, Run: run}, true, now, false)
		switch decision {
		case lifecycle.Replay:
			return g, true
		case lifecycle.Conflict:
			if g.Name == name {
				return g, false
			}
			return Grant{}, false
		}
	}
	return Grant{Name: name, Identity: identity, RunID: run, Expires: now.Add(ttl)}, true
}

func Active(g Grant, name, identity, run string, now time.Time) bool {
	return lifecycle.Matches(asLifecycle(g), lifecycle.Grant{Name: name, Owner: identity, Run: run}, now, true)
}

func asLifecycle(g Grant) lifecycle.Grant {
	return lifecycle.Grant{Name: g.Name, Owner: g.Identity, Run: g.RunID, Expires: g.Expires}
}
