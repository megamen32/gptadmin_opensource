package bitwarden

import (
	"errors"
	"sort"
)

// Plan decides what to do with each secret. It is pure: it reads the state
// from the last sync, the Bitwarden copy and the GPT Admin copy, and returns the
// actions. Each value is compared by its HMAC with key, never by the value
// itself. Remote and local sets must come from two successful reads: a failed
// read is not planned at all.

// ActionKind is one row of the plan.
type ActionKind string

const (
	ActionNothing       ActionKind = "nothing"
	ActionUpdateDetails ActionKind = "update_details"
	ActionCopyIn        ActionKind = "copy_in"
	ActionPushOut       ActionKind = "push_out"
	ActionRecordSame    ActionKind = "record_same"
	ActionConflict      ActionKind = "conflict"
	ActionMissing       ActionKind = "missing"
	ActionForget        ActionKind = "forget"
)

var errPlanKey = errors.New("bitwarden: the plan needs a hash key")

// Copied is what was last copied for one external key: the HMAC of the value
// then, and how many reads in a row did not find the item.
type Copied struct {
	ValueHash    string
	MissingReads int
}

// LocalSecret is the GPT Admin copy of a secret.
type LocalSecret struct {
	Value   string
	Name    string
	Account string
	Scope   []string
}

// Action is one planned step. Remote is the Bitwarden secret, Local the GPT
// Admin secret, ValueHash the HMAC of the value both sides now hold.
// Applying an action with a remote secret also resets its MissingReads.
type Action struct {
	Kind      ActionKind
	External  string
	Remote    Secret
	Local     LocalSecret
	ValueHash string
}

// Plan returns one action per external key seen in last, remote or local, in
// key order. unreadable holds the ids of items that are there but could not be
// decrypted: nothing is done with them, and they do not count as missing.
func Plan(key []byte, last map[string]Copied, remote []Secret, unreadable []string, local map[string]LocalSecret) ([]Action, error) {
	if len(key) == 0 {
		return nil, errPlanKey
	}
	remoteByKey := make(map[string]Secret, len(remote))
	for _, s := range remote {
		remoteByKey[s.External] = s
	}
	skip := make(map[string]bool, len(unreadable))
	for _, id := range unreadable {
		skip[externalPrefix+id] = true
	}
	keys := unionKeys(last, remoteByKey, local)
	out := make([]Action, 0, len(keys))
	for _, ext := range keys {
		if skip[ext] {
			out = append(out, Action{Kind: ActionNothing, External: ext})
			continue
		}
		r, hasR := remoteByKey[ext]
		l, hasL := local[ext]
		c, hasC := last[ext]
		out = append(out, decide(key, ext, r, hasR, l, hasL, c, hasC))
	}
	return out, nil
}

func unionKeys(last map[string]Copied, remote map[string]Secret, local map[string]LocalSecret) []string {
	seen := map[string]bool{}
	for k := range last {
		seen[k] = true
	}
	for k := range remote {
		seen[k] = true
	}
	for k := range local {
		seen[k] = true
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// decide is the table of the design, one case per branch.
func decide(key []byte, ext string, r Secret, hasR bool, l LocalSecret, hasL bool, c Copied, hasC bool) Action {
	act := Action{External: ext}
	if !hasR {
		if !hasC {
			act.Kind = ActionNothing
		} else if c.MissingReads == 0 {
			act.Kind = ActionMissing
		} else {
			act.Kind = ActionForget
		}
		return act
	}

	remoteHash := ValueHash(key, r.Value)
	remoteChanged := !hasC || remoteHash != c.ValueHash
	localHash := ""
	localChanged := hasL && (!hasC || ValueHash(key, l.Value) != c.ValueHash)
	if hasL {
		localHash = ValueHash(key, l.Value)
	}

	switch {
	case remoteChanged && hasL && localChanged:
		act.Remote, act.Local = r, l
		if remoteHash == localHash {
			act.Kind, act.ValueHash = ActionRecordSame, remoteHash
		} else {
			act.Kind = ActionConflict
		}
	case remoteChanged:
		act.Kind, act.Remote = ActionCopyIn, r
	case localChanged:
		act.Kind, act.Local = ActionPushOut, l
	case hasL && differsInDetails(r, l):
		act.Kind, act.Remote, act.Local = ActionUpdateDetails, r, l
	default:
		act.Kind = ActionNothing
	}
	return act
}

// differsInDetails is true when the name, account or scope of the two copies differ.
func differsInDetails(r Secret, l LocalSecret) bool {
	if r.Name != l.Name || r.Account != l.Account || len(r.Scope) != len(l.Scope) {
		return true
	}
	a := append([]string{}, r.Scope...)
	b := append([]string{}, l.Scope...)
	sort.Strings(a)
	sort.Strings(b)
	for i := range a {
		if a[i] != b[i] {
			return true
		}
	}
	return false
}
