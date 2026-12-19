package hub

import (
	"errors"
	"log"
)

const invalidQueueEnvReason = "queue_invalid_env"
const invalidQueueEnvMessage = "shell environment values must be strings"

var errInvalidQueueEnvironment = errors.New(invalidQueueEnvMessage)

// The executor's queue wire requires string values, including for resolved
// vault entries. Do not coerce, omit or expose a bad value or its name.
func validateShellQueueEnvironment(raw any) error {
	if raw == nil {
		return nil
	}
	env, ok := raw.(map[string]any)
	if !ok {
		return errInvalidQueueEnvironment
	}
	for _, value := range env {
		if _, ok := value.(string); !ok {
			return errInvalidQueueEnvironment
		}
	}
	return nil
}

func verifiedMalformedShellQueueEnvironment(job *shellJob) bool {
	// Do not inspect undecrypted peer-owned pending input, or interpret
	// legacy fields in a sealed original as the actual executor envelope.
	return job.ToolName == "shell_exec" && job.Status == "queued" &&
		job.StartedAt == 0 && job.DoneAt == 0 && job.Result == nil && job.Error == nil &&
		!job.quorumPendingUnmaterialized && len(job.originalCommand) == 0 &&
		validateShellQueueEnvironment(job.Env) != nil
}

// Caller has already verified the executor and the local delivery owner.
func (s *Server) refuseMalformedShellQueueEnvironmentLocked(job *shellJob) error {
	change := s.beginTaskMutationLocked(job.ID)
	job.Status = "failed"
	job.DoneAt = nowFloat()
	job.Error = map[string]any{"code": invalidQueueEnvReason,
		"message": invalidQueueEnvMessage, "executed": false}
	job.ClientHistory = false
	s.finishTaskRecordsLocked(job.ID, job.Status, job.Error)
	if err := change.commit(); err != nil {
		return err
	}
	log.Printf("queue entry rejected: %s (%s)", invalidQueueEnvReason, invalidQueueEnvMessage)
	s.cond.Broadcast()
	return nil
}
