// Package lifecycle contains decisions shared by server and reader grants.
package lifecycle

import (
	"regexp"
	"strings"
	"time"
)

type Grant struct {
	Name, Owner, Run string
	Expires          time.Time
	Revoked          bool
}

type ClaimDecision uint8

const (
	New ClaimDecision = iota
	Replay
	Conflict
)

func Live(g Grant, now time.Time) bool { return !g.Revoked && now.Before(g.Expires) }

// Matches also permits owner revocation after expiry when requireLive is false.
func Matches(g, holder Grant, now time.Time, requireLive bool) bool {
	return g.Name == holder.Name && g.Owner == holder.Owner && g.Run == holder.Run && (!requireLive || Live(g, now))
}

// Claim distinguishes strict Server ID collisions from idempotent reader runs.
func Claim(existing, candidate Grant, present bool, now time.Time, rejectExisting bool) ClaimDecision {
	if !present {
		return New
	}
	if rejectExisting {
		return Conflict
	}
	if !Live(existing, now) {
		return New
	}
	if existing.Name == candidate.Name {
		if Matches(existing, candidate, now, true) {
			return Replay
		}
		return Conflict
	}
	if existing.Owner == candidate.Owner {
		return Conflict
	}
	return New
}

var serverLabel = regexp.MustCompile(`^[0-9]+-[a-z0-9-]+-[a-z0-9]+$`)

// ReservedServerLabel is intentionally broader than routable Server labels.
func ReservedServerLabel(label string) bool { return serverLabel.MatchString(label) }

func ServerLabelID(label string) (string, bool) {
	if !ReservedServerLabel(label) {
		return "", false
	}
	i := strings.LastIndex(label, "-")
	if i < 0 || len(label)-i-1 != 12 {
		return "", false
	}
	for _, c := range label[i+1:] {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return "", false
		}
	}
	return label[i+1:], true
}
