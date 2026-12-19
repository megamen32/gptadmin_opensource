package hub

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

var errPrivateOriginalPoll = errors.New("private original offer unavailable")

type privateOriginalOffer struct {
	ReceiptID string
	Envelope  []byte
}

// privateOriginalPoll is an in-process capability for one locally settled
// receipt. Not an HTTP handler: there is by construction no transport
// choice, generic dispatch, writer, or quorum API in its invocation.
type privateOriginalPoll func(context.Context) (privateOriginalOffer, error)

// The constructor is deliberately private and has no production caller. Its
// digest is bound to the exact already-settled opaque input, not a proof of
// the author or effect class. Those checks still precede any executor claim.
func (s *Server) newPrivateOriginalPoll(name, token, id string, originalDigest [32]byte) privateOriginalPoll {
	tokenDigest := sha256.Sum256([]byte(token))
	target := "shell:" + name
	var pinned localShellExecutorIdentity
	var publicKey string
	s.mu.Lock()
	if validPrivateOriginalScope(name, token, id, originalDigest) && s.privateOriginalLocalOnlyLocked() && s.privateOriginalCredentialLocked(target, tokenDigest) {
		pinned = *s.localShellIdentityLocked(target)
		publicKey = s.localExecutors[target]["public_key"]
	}
	s.mu.Unlock()
	return func(ctx context.Context) (privateOriginalOffer, error) {
		if ctx.Err() != nil || pinned.ID == "" {
			return privateOriginalOffer{}, errPrivateOriginalPoll
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.privateOriginalLocalOnlyLocked() || !s.privateOriginalCredentialLocked(target, tokenDigest) ||
			*s.localShellIdentityLocked(target) != pinned || s.localExecutors[target]["public_key"] != publicKey {
			return privateOriginalOffer{}, errPrivateOriginalPoll
		}
		row, err := s.readPrivateOriginalRow(ctx, id)
		if err != nil || row.OwnerID != s.taskOwner.id || row.ID != id || row.Server != name || row.ReceiptTarget != target ||
			row.LocalExecutor == nil || *row.LocalExecutor != pinned || row.Status != "queued" ||
			row.StartedAt != 0 || row.DoneAt != 0 || row.ToolName != "shell_exec" || row.CreatedAt <= 0 || s.requestTTLExpiredLocked(row.CreatedAt) ||
			row.RequestKey == "" || row.VaultUse != nil || row.ApprovalID != "" || row.ParentTaskID != "" || row.Result != nil || row.Error != nil ||
			len(row.ReceiptRedactionSealed) != 0 || len(row.SealedPending) == 0 {
			return privateOriginalOffer{}, errPrivateOriginalPoll
		}
		plain, err := s.openLocalPendingValue(quorumPendingShellNamespace, id, row.SealedPending)
		if err != nil {
			return privateOriginalOffer{}, errPrivateOriginalPoll
		}
		var input quorumPendingShellInput
		if json.Unmarshal(plain, &input) != nil || len(input.OriginalCommand) == 0 || !operationwire.OriginalCommandSizeAllowed(input.OriginalCommand) ||
			sha256.Sum256(input.OriginalCommand) != originalDigest || ctx.Err() != nil || input.Cmd != "" || input.Cwd != "" ||
			len(input.Arguments) != 0 || len(input.Env) != 0 || len(input.SecretValues) != 0 || input.FilesystemACL != nil {
			return privateOriginalOffer{}, errPrivateOriginalPoll
		}
		return privateOriginalOffer{ReceiptID: id, Envelope: input.OriginalCommand}, nil
	}
}

func validPrivateOriginalScope(name, token, id string, digest [32]byte) bool {
	return name != "" && name == canonicalShellQueueName(name) && !strings.ContainsAny(name, "/\\") &&
		len(token) >= 32 && id != "" && len(id) <= 256 && !strings.HasSuffix(id, historySuffix(name)) && digest != ([32]byte{})
}

// Network-configured modes are out of scope; no bypass of a real authority.
func (s *Server) privateOriginalLocalOnlyLocked() bool {
	return !s.taskRuntimeClosed && s.taskOwner != nil && !s.stoppingPolls && s.cfg.ConfigDir != "" &&
		(s.cfg.MeshMode == "" || s.cfg.MeshMode == "standalone") && s.cfg.NodeIdentityFile == "" && s.cfg.NodeSeedURL == "" && s.cfg.NodePeersJSON == "" &&
		s.cfg.QuorumConfigFile == "" && s.cfg.LegacyQuorumConfigFile == "" && s.cfg.OrderedConfigFile == "" &&
		s.quorumNode == nil && s.ordered == nil && s.memberQuorumHubs.Current() == ""
}

func (s *Server) privateOriginalCredentialLocked(target string, digest [32]byte) bool {
	token := s.localExecutorTokens[target]
	want := sha256.Sum256([]byte(token))
	agent := s.agents[target]
	return len(token) >= 32 && subtle.ConstantTimeCompare(want[:], digest[:]) == 1 &&
		s.localShellIdentityLocked(target) != nil && agent != nil && agent.Status != "disabled" &&
		agent.Status != "awaiting_approval" && truthyAny(agent.Meta["approved"]) && truthyAny(agent.Meta["local_executor"])
}

// Use the authoritative local primary-key row. No lazy schema migration,
// ownership adoption, lease, or projection mutation is allowed in a poll.
func (s *Server) readPrivateOriginalRow(ctx context.Context, id string) (persistedShellTask, error) {
	var p persistedShellTask
	err := s.withTaskReadDatabaseContext(ctx, func(tx *sql.Tx) error {
		var payload []byte
		const maxSettledRow = 128 << 10
		if err := tx.QueryRowContext(ctx, "SELECT payload,revision FROM task_records WHERE kind='shell' AND key=? AND length(payload)<=?", id, maxSettledRow).Scan(&payload, &p.Revision); err != nil {
			return err
		}
		return json.Unmarshal(payload, &p)
	})
	return p, err
}
