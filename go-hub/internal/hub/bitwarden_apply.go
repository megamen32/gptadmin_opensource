package hub

import (
	"github.com/megamen32/gptadmin/go-hub/internal/bitwarden"
)

// applyPlan turns the planned actions into the next store state. It is pure:
// the caller passes the time, a source of new ids, the hash key and the
// results of the pushes it made. Records to write are returned, not written.

const (
	conflictText    = "changed in Bitwarden and in BezHands since the last sync; both values are kept, set the same password in one of them"
	pushFailedText  = "the new password is not in Bitwarden yet; it is retried every minute"
	syncRecordLabel = "GPTADMIN_SECRET"
)

// applyInput is what applyPlan needs besides the plan.
type applyInput struct {
	Key    []byte
	Now    int64
	Fresh  func() string
	Pushed map[string]pushResult
}

// pushResult is the outcome of one push: the new hash, or the problem to show.
type pushResult struct {
	Hash    string
	Problem string
}

// secretWrite is an encrypted record the caller must write before saving state.
type secretWrite struct {
	Ref   string
	Value string
}

// applyResult is the next state, the records to write, and counts by kind.
type applyResult struct {
	Requests map[string]persistedSecretRequest
	Writes   []secretWrite
	Counts   map[string]int
}

func applyPlan(requests map[string]persistedSecretRequest, actions []bitwarden.Action, in applyInput) applyResult {
	out := make(map[string]persistedSecretRequest, len(requests))
	for ref, r := range requests {
		out[ref] = r
	}
	res := applyResult{Counts: map[string]int{}}
	for _, a := range actions {
		switch a.Kind {
		case bitwarden.ActionCopyIn:
			applyCopyIn(out, a, in, &res)
		case bitwarden.ActionForget:
			if forgetItem(out, a.External) {
				res.Counts["forget"]++
			}
		case bitwarden.ActionUpdateDetails:
			setCurrent(out, a.External, &res, "update_details", func(r *persistedSecretRequest) {
				r.Name, r.Account, r.Scope = a.Remote.Name, a.Remote.Account, append([]string(nil), a.Remote.Scope...)
				r.SyncProblem = ""
			})
		case bitwarden.ActionRecordSame:
			setCurrent(out, a.External, &res, "record_same", func(r *persistedSecretRequest) {
				r.ExternalHash, r.SyncProblem = a.ValueHash, ""
			})
		case bitwarden.ActionConflict:
			setCurrent(out, a.External, &res, "conflict", func(r *persistedSecretRequest) {
				r.SyncProblem = conflictText
			})
		case bitwarden.ActionPushOut:
			applyPush(out, a.External, in.Pushed[a.External], &res)
		}
	}
	res.Requests = out
	return res
}

// applyCopyIn makes the Bitwarden value the current one. The previous current
// becomes NAME.old, and an earlier NAME.old of the same item is dropped.
func applyCopyIn(out map[string]persistedSecretRequest, a bitwarden.Action, in applyInput, res *applyResult) {
	ref := in.Fresh()
	created := persistedSecretRequest{
		Name:             a.Remote.Name,
		Scope:            append([]string(nil), a.Remote.Scope...),
		Account:          a.Remote.Account,
		Remember:         true,
		External:         a.External,
		ExternalHash:     bitwarden.ValueHash(in.Key, a.Remote.Value),
		Ref:              ref,
		TokenHash:        hashSecretToken(in.Fresh()),
		OwnerFingerprint: sharedVault,
		Label:            a.Remote.Name,
		EnvName:          syncRecordLabel,
		Status:           "ready",
		CreatedAt:        in.Now,
		ExpiresAt:        rememberedSecretExpiry,
	}
	if cur := planRefs(out)[a.External]; cur != "" {
		prev := out[cur]
		prev.Name, prev.ExternalOld = prev.Name+previousSecretSuffix, true
		out[cur] = prev
		for other, r := range out {
			if other != cur && r.ExternalOld && r.External == a.External {
				delete(out, other)
			}
		}
	}
	out[ref] = created
	res.Writes = append(res.Writes, secretWrite{Ref: ref, Value: a.Remote.Value})
	res.Counts["copy_in"]++
}

// applyPush records the result of one push. Without a result nothing changes.
func applyPush(out map[string]persistedSecretRequest, ext string, pr pushResult, res *applyResult) {
	if pr.Hash != "" {
		setCurrent(out, ext, res, "push_out", func(r *persistedSecretRequest) {
			r.ExternalHash, r.SyncProblem = pr.Hash, ""
		})
		return
	}
	if pr.Problem != "" {
		setCurrent(out, ext, res, "push_failed", func(r *persistedSecretRequest) {
			r.SyncProblem = pr.Problem
		})
	}
}

// setCurrent changes the current record of an item, if it has one.
func setCurrent(out map[string]persistedSecretRequest, ext string, res *applyResult, kind string, change func(*persistedSecretRequest)) {
	ref := planRefs(out)[ext]
	if ref == "" {
		return
	}
	r := out[ref]
	change(&r)
	out[ref] = r
	res.Counts[kind]++
}

// forgetItem removes every record of an item, the current one and its NAME.old.
func forgetItem(out map[string]persistedSecretRequest, ext string) bool {
	found := false
	for ref, r := range out {
		if r.External == ext && ext != "" {
			delete(out, ref)
			found = true
		}
	}
	return found
}
