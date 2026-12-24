package hub

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
)

// The leading node turns its access state into one signed decision per
// connection. Every other node and every executor checks those decisions on its
// own, so an ordinary command needs no question to the leader. This file holds
// the decisions themselves; connection_rights_state.go keeps and distributes
// them, connection_rights_admission.go uses them.

const (
	connectionRightsDefaultTTL = 24 * time.Hour
	connectionRightsMaxTTL     = 720 * time.Hour
	connectionRightsRenewal    = time.Hour
	// A heartbeat reply names at most this many revocations. The rest travel
	// with the commands they concern.
	connectionRightsMaxUpdates = 32
)

func connectionRightsTTLFromEnv() time.Duration {
	const name = "GPTADMIN_CONNECTION_RIGHTS_TTL_HOURS"
	raw := env(name, "")
	hours := positiveIntEnv(name, 0)
	ttl := time.Duration(hours) * time.Hour
	if raw != "" && (hours == 0 || ttl > connectionRightsMaxTTL) {
		log.Printf("%s must be a whole number from 1 to 720; using 24", name)
		return connectionRightsDefaultTTL
	}
	if hours == 0 {
		return connectionRightsDefaultTTL
	}
	return ttl
}

// connectionGrant is what the access state gives one live connection now. A
// connection that is absent has no access.
type connectionGrant struct {
	machines []string
	until    time.Time // zero: no end of its own
}

type connectionRecords map[connectionrights.Subject]connectionrights.Record

var hubConnectionSubject = connectionrights.SubjectOf(connectionrights.KindHub, "internal")

// profileMachines lists the executors that a resolved profile can reach. A
// target this function does not know may lead to any machine, so it does not
// narrow: the Hub still checks the exact target and tool of every call.
func profileMachines(targets []string) []string {
	machines := []string{connectionrights.NoMachine}
	for _, target := range targets {
		if target == "hub" || target == "control:hub" || target == "webhooks" {
			continue
		}
		name := ""
		for _, prefix := range []string{"shell:", "file:", "control:", "mcp:shell:"} {
			if rest, found := strings.CutPrefix(target, prefix); found {
				name, _, _ = strings.Cut(rest, ":")
				break
			}
		}
		if name == "" {
			return []string{"*"}
		}
		machines = append(machines, name)
	}
	if len(machines) > 1 {
		machines = machines[1:]
	}
	slices.Sort(machines)
	return slices.Compact(machines)
}

// connectionGrants reads the access state the same way an ordinary request is
// admitted: no profile means no narrowing, a missing profile means no machine.
func connectionGrants(clients map[string]oauthClientMetadata, tokens map[string]managedMCPToken, profiles map[string]AccessProfile,
	resolve func(AccessProfile) AccessProfile, lifecycle bool, now time.Time) map[connectionrights.Subject]connectionGrant {
	grants := map[connectionrights.Subject]connectionGrant{hubConnectionSubject: {machines: []string{"*"}}}
	resolved := map[string][]string{}
	machines := func(profileID string) []string {
		if profileID == "" {
			return []string{"*"}
		}
		if known, ok := resolved[profileID]; ok {
			return known
		}
		names := []string{connectionrights.NoMachine}
		if profile, ok := profiles[profileID]; ok {
			names = profileMachines(resolve(profile).AllowedTargets)
		}
		resolved[profileID] = names
		return names
	}
	for id, client := range clients {
		parent, registered := clients[client.RegistrationID]
		if client.Revoked || client.FirstGrant || client.RegistrationID != "" && (!registered || parent.Revoked) {
			continue
		}
		grant := connectionGrant{machines: machines(client.ProfileID)}
		switch {
		case oauthHasOwnerRole(client):
			grant.machines = []string{"*"}
		case client.ProfileID == "" && client.Onboarded:
			grant.machines = []string{connectionrights.NoMachine}
		}
		grants[connectionrights.SubjectOf(connectionrights.KindOAuth, id)] = grant
	}
	for id, token := range tokens {
		if token.RevokedAt != 0 || token.TokenKind == "oauth_refresh" || token.TokenKind == "legacy_ctl" ||
			token.OwnerDelegate != "" && !token.currentOwnerConsent(clients[token.OwnerDelegate], profiles, now.Unix()) ||
			token.ProfileVersion != 0 && !token.matchesDelegatedRevision(profiles[token.ProfileID]) {
			continue
		}
		grant := connectionGrant{}
		if token.ExpiresAt > 0 && (lifecycle || token.BootstrapDigest != "" || token.ProfileVersion != 0) {
			if grant.until = time.Unix(token.ExpiresAt, 0); !now.Before(grant.until) {
				continue
			}
		}
		profileID := token.ProfileID
		if profileID == "" {
			profileID = clients[token.ClientID].ProfileID
		}
		grant.machines = machines(profileID)
		grants[connectionrights.SubjectOf(connectionrights.KindToken, id)] = grant
	}
	return grants
}

type connectionRightsClock struct {
	generation uint64
	now        time.Time
	ttl        time.Duration
}

// signConnectionGrants returns the complete next set of records. An unchanged
// decision keeps its record until it is due for renewal, so replicas see a new
// revision only when something changed or about once an hour.
func signConnectionGrants(key ed25519.PrivateKey, prior connectionRecords, grants map[connectionrights.Subject]connectionGrant, at connectionRightsClock) (connectionRecords, error) {
	next := maps.Clone(prior)
	if next == nil {
		next = connectionRecords{}
	}
	var failed error
	issue := func(subject connectionrights.Subject, machines []string, until time.Time) {
		before, known := prior[subject]
		// A decision never ends before the one it replaces. An executor may then
		// forget an expired record without reviving an older grant.
		if known && before.Record.NotAfter.After(until) {
			until = *before.Record.NotAfter
		}
		record, err := connectionrights.Issue(key, subject, connectionrights.Version(at.generation, at.now, before.Record.Version), machines, until)
		if err != nil {
			failed = errors.Join(failed, err)
			return
		}
		next[subject] = record
	}
	for subject, before := range prior {
		_, live := grants[subject]
		switch {
		case live:
		case connectionrights.Expired(before, at.now):
			delete(next, subject)
		case !connectionrights.Revoked(before):
			issue(subject, nil, *before.Record.NotAfter)
		}
	}
	renewal := min(connectionRightsRenewal, at.ttl/4)
	for subject, grant := range grants {
		until, due := at.now.Add(at.ttl), at.now.Add(at.ttl-renewal)
		if !grant.until.IsZero() && grant.until.Before(until) {
			until = grant.until
		}
		if until.Before(due) {
			due = until.Truncate(time.Second)
		}
		before, known := prior[subject]
		if known && connectionrights.Grants(before, grant.machines) && !before.Record.NotAfter.Before(due) {
			continue
		}
		machines := grant.machines
		if _, err := connectionrights.Issue(key, subject, 1, machines, until); errors.Is(err, connectionrights.ErrTooManyMachines) {
			failed = errors.Join(failed, err)
			machines = []string{connectionrights.NoMachine}
			if known && connectionrights.Grants(before, machines) && !before.Record.NotAfter.Before(due) {
				continue
			}
		}
		issue(subject, machines, until)
	}
	return next, failed
}

// mergeConnectionRecords keeps the newest decision per connection. Records of a
// leader that missed a revocation cannot replace it, and a leader that forgot a
// live decision does not erase it here.
func mergeConnectionRecords(prior connectionRecords, received []connectionrights.Record, key ed25519.PublicKey, now time.Time) (connectionRecords, error) {
	next := connectionRecords{}
	for subject, record := range prior {
		if !connectionrights.Expired(record, now) {
			next[subject] = record
		}
	}
	for _, record := range received {
		if err := connectionrights.Verify(key, record); err != nil {
			return nil, err
		}
		if known, ok := next[record.Record.Subject]; !ok || record.Record.Version > known.Record.Version {
			next[record.Record.Subject] = record
		}
	}
	return next, nil
}

// connectionUpdates are the revocations an executor may not have met yet, the
// newest first. Text keeps the signed numbers exact inside loosely typed settings.
func connectionUpdates(records connectionRecords, now time.Time) []string {
	var revoked []connectionrights.Record
	for _, record := range records {
		if connectionrights.Revoked(record) && !connectionrights.Expired(record, now) {
			revoked = append(revoked, record)
		}
	}
	slices.SortFunc(revoked, func(a, b connectionrights.Record) int {
		if a.Record.Version > b.Record.Version {
			return -1
		}
		return 1
	})
	var updates []string
	for _, record := range revoked[:min(len(revoked), connectionRightsMaxUpdates)] {
		if raw, err := connectionrights.Encode(record); err == nil {
			updates = append(updates, string(raw))
		}
	}
	return updates
}

// connectionSubject names whose decision a queued job needs. Work without an
// authenticated connection was started by the Hub itself or its administrator.
func connectionSubject(caller *taskCaller) connectionrights.Subject {
	if caller == nil || caller.CallerOrigin == nil || caller.CallerOrigin.Source != "authenticated_mcp" || caller.CallerOrigin.ConnectionID == "" {
		return hubConnectionSubject
	}
	id := caller.CallerOrigin.ConnectionID
	if id == caller.TokenID {
		return connectionrights.SubjectOf(connectionrights.KindToken, id)
	}
	return connectionrights.SubjectOf(connectionrights.KindOAuth, id)
}

func claimsSubject(claims map[string]any) connectionrights.Subject {
	if id := firstString(claims, "jti"); id != "" {
		return connectionrights.SubjectOf(connectionrights.KindToken, id)
	}
	return connectionrights.SubjectOf(connectionrights.KindOAuth, oauthConnectionID(claims))
}

type connectionRightsBundle struct {
	Schema   int    `json:"schema"`
	Revision string `json:"revision"`
	// Generation is the access state these decisions were made from.
	Generation uint64                    `json:"generation,omitempty"`
	Unchanged  bool                      `json:"unchanged,omitempty"`
	Key        string                    `json:"key,omitempty"`
	TokenKID   string                    `json:"token_kid,omitempty"`
	Issuers    []string                  `json:"issuers,omitempty"`
	Resources  []string                  `json:"resources,omitempty"`
	Records    []connectionrights.Record `json:"records,omitempty"`
}

func (b connectionRightsBundle) withRecords(records connectionRecords) connectionRightsBundle {
	b.Records = slices.SortedFunc(maps.Values(records), func(a, b connectionrights.Record) int {
		return slices.Compare(a.Record.Subject[:], b.Record.Subject[:])
	})
	b.Schema, b.Revision, b.Unchanged = 1, "", false
	raw, _ := json.Marshal(b)
	b.Revision = sha256Hex(raw)
	return b
}
