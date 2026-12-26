package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
)

const maxChildTaskCheckpoint = 4096
const maxChildTaskCheckpoints = 128

type childTaskCheckpoint struct {
	JobID        string
	ChildRef     string
	Tool         string
	History      bool
	Scope        string
	Profile      string
	Executor     string
	Continuation mcpclient.ChildTaskContinuation
}

func (s *Server) childTaskCheckpointDir() string {
	if s.cfg.OutboxDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.OutboxDir, ".child-task-references")
}

func (s *Server) saveChildTaskCheckpoint(ctx context.Context, job, ref, tool, scope, profile string, continuation mcpclient.ChildTaskContinuation) error {
	dir := s.childTaskCheckpointDir()
	if dir == "" || !safeReceiptID(job) || s.identity == nil || s.identity.Fingerprint == "" ||
		ref == "" || tool == "" || profile == "" || mcpclient.ValidateScope(scope) != nil {
		return errors.New("invalid bound child task checkpoint")
	}
	waitHistoryStart(ctx)
	history, _ := ctx.Value(historyKey{}).(*hub.HistoryRow)
	if history != nil && history.ID != job {
		return errors.New("child task checkpoint does not match local history admission")
	}
	entry := childTaskCheckpoint{JobID: job, ChildRef: ref, Tool: tool, History: history != nil, Scope: scope, Profile: profile,
		Executor: s.identity.Fingerprint, Continuation: continuation}
	raw, err := json.Marshal(entry)
	if err != nil || len(raw) > maxChildTaskCheckpoint {
		return errors.New("child task checkpoint exceeds its storage bound")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	capacity := flock.New(filepath.Join(s.cfg.OutboxDir, ".child-task-capacity.lock"), flock.SetPermissions(0600))
	if err := capacity.Lock(); err != nil {
		return err
	}
	defer capacity.Unlock()
	path := filepath.Join(dir, job+".json")
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.New("child task Job already has a checkpoint")
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	entries, err := d.ReadDir(maxChildTaskCheckpoints)
	d.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(entries) >= maxChildTaskCheckpoints {
		return errors.New("child task checkpoint capacity exhausted")
	}
	cipher, err := s.handoffCipher()
	if err != nil {
		return err
	}
	nonce := make([]byte, cipher.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	return writeOutboxFile(path, cipher.Seal(nonce, nonce, raw, childTaskCheckpointAAD(job)))
}

func (s *Server) removeChildTaskCheckpoint(job string) {
	if dir := s.childTaskCheckpointDir(); dir != "" && safeReceiptID(job) {
		_ = os.Remove(filepath.Join(dir, job+".json"))
	}
}

func childTaskCheckpointAAD(job string) []byte {
	return []byte("child-task-reference/" + job)
}

func (s *Server) readChildTaskCheckpoint(path, job string, checkpoint *childTaskCheckpoint) error {
	cipher, err := s.handoffCipher()
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	n := cipher.NonceSize()
	max := maxChildTaskCheckpoint + n + cipher.Overhead()
	protected, err := io.ReadAll(io.LimitReader(f, int64(max+1)))
	if err != nil || len(protected) < n || len(protected) > max {
		return errors.New("invalid protected child task checkpoint")
	}
	raw, err := cipher.Open(nil, protected[:n], protected[n:], childTaskCheckpointAAD(job))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, checkpoint)
}

func (s *Server) scanChildTaskCheckpoints(ctx context.Context) {
	dir := s.childTaskCheckpointDir()
	if ctx.Err() != nil || s.identity == nil || s.identity.Fingerprint == "" || dir == "" {
		return
	}
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	defer d.Close()
	entries, err := d.ReadDir(maxChildTaskCheckpoints)
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !entry.Type().IsRegular() || !safeReceiptID(id) {
			continue
		}
		var checkpoint childTaskCheckpoint
		if err := s.readChildTaskCheckpoint(filepath.Join(dir, entry.Name()), id, &checkpoint); err != nil ||
			checkpoint.JobID != id || checkpoint.Executor != s.identity.Fingerprint ||
			checkpoint.ChildRef == "" || checkpoint.Tool == "" || checkpoint.Profile == "" || mcpclient.ValidateScope(checkpoint.Scope) != nil {
			continue
		}
		if time.Since(time.UnixMilli(checkpoint.Continuation.ExpiresAt)) > 2*time.Minute {
			s.removeChildTaskCheckpoint(id)
			continue
		}
		s.tryRecoverChildTask(ctx, checkpoint)
	}
}

func (s *Server) tryRecoverChildTask(queueCtx context.Context, checkpoint childTaskCheckpoint) {
	if s.hub == nil || queueCtx.Err() != nil {
		return
	}
	// The receipt sender owns any terminal payload first; never replace it by
	// asking the child again when an outbox write had already succeeded.
	outbox := filepath.Join(s.cfg.OutboxDir, checkpoint.JobID+".json")
	if _, err := os.Lstat(outbox); !errors.Is(err, os.ErrNotExist) {
		return
	}
	// The same drain and cancellation table fences active and restarted
	// callbacks. A new process still uses the original executor identity.
	s.callbackMu.Lock()
	if s.callbackCancels[checkpoint.JobID] != nil || len(s.callbackCancels) >= maxOperationCallbacks {
		s.callbackMu.Unlock()
		return
	}
	ctx, finish, ok := s.beginCallbackLocked(checkpoint.JobID, false)
	s.callbackMu.Unlock()
	if !ok {
		return
	}
	go func() {
		defer finish()
		s.recoverOneChildTask(ctx, checkpoint)
	}()
}

func (s *Server) recoverOneChildTask(ctx context.Context, checkpoint childTaskCheckpoint) {
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	terminal, err := s.hub.VerifyChildTaskResume(checkCtx, s.cfg.Name, checkpoint.JobID,
		checkpoint.ChildRef, checkpoint.Tool, checkpoint.Scope, checkpoint.Profile)
	cancel()
	if terminal && err == nil {
		s.removeChildTaskCheckpoint(checkpoint.JobID)
		return
	}
	if err != nil || ctx.Err() != nil {
		return
	}
	var history hub.HistoryRow
	if checkpoint.History {
		if err := s.readHistoryFile(checkpoint.JobID+".meta", &history); err != nil ||
			history.ID != checkpoint.JobID || history.Scope == "" {
			return
		}
		if history.Done > 0 {
			var original hub.TaskResult
			if err := s.readHistoryFile(checkpoint.JobID+".result", &original); err == nil && original.ID == checkpoint.JobID {
				s.deliverCallbackResult(original)
			}
			return
		}
	}
	payload := hub.TaskResult{ID: checkpoint.JobID}
	agent, err := s.supervisor.Agent(checkpoint.ChildRef)
	if err != nil || agent.OwnerProfileID != checkpoint.Profile {
		payload.Error = "mcp child: original Tasks binding cannot be verified; do not retry"
	} else {
		ctx = mcpclient.WithExpectedGeneration(ctx, s.childMCP.Generation(checkpoint.ChildRef))
		result, err := s.childMCP.ResumeChildTask(ctx, agent, checkpoint.Scope, checkpoint.Continuation)
		if err != nil {
			payload.Error = err.Error()
		} else {
			payload.Result = mcpText("Child MCP tool completed", map[string]any{"ref": checkpoint.ChildRef, "name": checkpoint.Tool, "result": result})
		}
	}
	s.journalEnd(payload, false)
	if checkpoint.History && s.saveHistory(history, payload) != nil {
		return
	}
	s.deliverCallbackResult(payload)
}
