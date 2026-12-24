// Package connectionrights defines the signed decision that travels with an
// ordinary queued command: which connection may still act, on which machines
// and until when. The leading node signs it, any Hub may carry it, and the
// executor checks it against a locally pinned public key.
//
// It reuses the v0.6 Rights record and its canonical bytes. Two things differ:
// the subject is a digest of the connection identity, not a client key, and the
// record is scoped to the fleet, so one record per connection is enough.
package connectionrights

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
)

const (
	// Capability is the poll parameter of an executor that enforces rights.
	Capability = "connection_rights"
	// Field carries one record in a queue offer.
	Field = "connection_rights"
	// UpdatesField carries recent revocations in a heartbeat reply, each as
	// the JSON text of one record.
	UpdatesField = "connection_rights_updates"

	domain       = "bezhands-connections-v1"
	scope        = "fleet"
	machineTool  = "machine"
	anyMachine   = "any"
	noMachine    = "none"
	maxMachines  = 64
	maxRecord    = 32 << 10
	keyInfo      = "bezhands/connection-rights/ed25519/v1"
	subjectLabel = "bezhands/connection-subject/v1"
)

// NoMachine names a live connection that may use a Hub but no machine.
const NoMachine = ""

// Kinds of connection identity. KindHub covers work a Hub starts itself.
const (
	KindOAuth = "oauth"
	KindToken = "token"
	KindHub   = "hub"
)

type Subject = originalenvelope.PublicKey
type Record = originalenvelope.SignedRights

var (
	ErrInvalid = errors.New("invalid signed connection rights")
	// ErrTooManyMachines keeps a long list from silently becoming "every machine".
	ErrTooManyMachines = errors.New("a connection can name at most 64 machines; allow every machine or split the profile")
)

func SubjectOf(kind, id string) Subject {
	return sha256.Sum256([]byte(subjectLabel + "\x00" + kind + "\x00" + id))
}

// SigningKey derives the signer from the secret that every node able to lead
// already shares for access tokens. No new secret is provisioned, and the
// derived key reveals nothing about that secret.
func SigningKey(secret string) (ed25519.PrivateKey, error) {
	if secret == "" {
		return nil, ErrInvalid
	}
	seed, err := hkdf.Key(sha256.New, []byte(secret), nil, keyInfo, ed25519.SeedSize)
	if err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func EncodeKey(key ed25519.PublicKey) string { return base64.RawURLEncoding.EncodeToString(key) }

func DecodeKey(text string) (ed25519.PublicKey, error) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(text)
	if err != nil || len(raw) != ed25519.PublicKeySize || EncodeKey(raw) != text {
		return nil, ErrInvalid
	}
	return raw, nil
}

// KeyID is a short public label for comparing nodes and naming local state.
func KeyID(key ed25519.PublicKey) string {
	digest := sha256.Sum256(key)
	return hex.EncodeToString(digest[:8])
}

func Anchor(key ed25519.PublicKey) (originalenvelope.Anchor, error) {
	if len(key) != ed25519.PublicKeySize {
		return originalenvelope.Anchor{}, ErrInvalid
	}
	return originalenvelope.Anchor{Domain: domain, Executor: scope, Owner: originalenvelope.PublicKey(key)}, nil
}

// Version orders decisions first by authority generation and then by time.
// A former leader that missed a newer generation cannot outrank it by renewing.
func Version(generation uint64, at time.Time, prior uint64) uint64 {
	next := min(generation, 1<<31-1)<<32 | uint64(at.Unix())&(1<<32-1)
	if next <= prior {
		return prior + 1
	}
	return next
}

func machineAction(name string) string {
	valid := name != "" && name != anyMachine && len(name) <= 80
	for i := 0; valid && i < len(name); i++ {
		b := name[i]
		valid = b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '-' || b == '_' || b == '.'
	}
	if valid {
		return "name:" + name
	}
	digest := sha256.Sum256([]byte(name))
	return "sha256:" + hex.EncodeToString(digest[:])
}

// permissions is the sorted, duplicate-free form that a record signs.
func permissions(machines []string) ([]originalenvelope.Permission, error) {
	allow := make([]originalenvelope.Permission, 0, len(machines))
	for _, name := range machines {
		if name == "*" {
			return []originalenvelope.Permission{{Tool: machineTool, Action: anyMachine}}, nil
		}
		action := noMachine
		if name != NoMachine {
			action = machineAction(name)
		}
		allow = append(allow, originalenvelope.Permission{Tool: machineTool, Action: action})
	}
	slices.SortFunc(allow, func(a, b originalenvelope.Permission) int { return strings.Compare(a.Action, b.Action) })
	allow = slices.Compact(allow)
	if len(allow) > maxMachines {
		return nil, ErrTooManyMachines
	}
	return allow, nil
}

// Grants reports whether a record already names exactly these machines.
func Grants(record Record, machines []string) bool {
	allow, err := permissions(machines)
	return err == nil && slices.Equal(allow, record.Record.Allow)
}

// Issue signs a complete decision. No machines means a revocation; "*" means
// every machine.
func Issue(key ed25519.PrivateKey, subject Subject, version uint64, machines []string, notAfter time.Time) (Record, error) {
	if len(key) != ed25519.PrivateKeySize || notAfter.IsZero() {
		return Record{}, ErrInvalid
	}
	allow, err := permissions(machines)
	if err != nil {
		return Record{}, err
	}
	until := notAfter.UTC().Truncate(time.Second)
	record := Record{Record: originalenvelope.Rights{Domain: domain, Executor: scope, Subject: subject,
		Version: version, Allow: allow, EffectClasses: []string{}, NotAfter: &until}}
	raw, err := originalenvelope.RightsSigningBytes(record.Record)
	if err != nil {
		return Record{}, ErrInvalid
	}
	record.Signature = ed25519.Sign(key, raw)
	return record, nil
}

func Verify(key ed25519.PublicKey, record Record) error {
	anchor, err := Anchor(key)
	if err != nil || record.Record.NotAfter == nil {
		return ErrInvalid
	}
	if _, err := originalenvelope.AuthenticateRights(anchor, record); err != nil {
		return ErrInvalid
	}
	return nil
}

func Revoked(record Record) bool { return len(record.Record.Allow) == 0 }

func Expired(record Record, at time.Time) bool {
	return record.Record.NotAfter == nil || !at.Before(*record.Record.NotAfter)
}

func AllowsMachine(record Record, name string) bool {
	if name == NoMachine {
		return false
	}
	return slices.Contains(record.Record.Allow, originalenvelope.Permission{Tool: machineTool, Action: anyMachine}) ||
		slices.Contains(record.Record.Allow, originalenvelope.Permission{Tool: machineTool, Action: machineAction(name)})
}

func Encode(record Record) (json.RawMessage, error) { return json.Marshal(record) }

func Decode(raw []byte) (Record, error) {
	if len(raw) == 0 || len(raw) > maxRecord {
		return Record{}, ErrInvalid
	}
	record, err := originalenvelope.DecodeSignedRights(raw)
	if err != nil {
		return Record{}, ErrInvalid
	}
	return record, nil
}
