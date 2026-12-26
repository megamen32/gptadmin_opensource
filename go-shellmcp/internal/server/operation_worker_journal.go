//go:build linux || darwin

package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func (s *Server) openWorkerOperationStorage(op string, create bool) (*os.Root, error) {
	location, _, valid := operationAddress(op)
	if s.cfg.IdentityDir == "" || !valid {
		return nil, errors.New("invalid worker operation storage")
	}
	storage := "shellmcp-workers"
	if location.sequenced {
		storage = "shellmcp-sequence-workers"
	}
	base := filepath.Join(s.cfg.IdentityDir, storage)
	path := filepath.Join(base, op)
	if create {
		if err := reserveWorkerOperationStorage(base, op); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(".")
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		root.Close()
		return nil, errors.New("worker operation storage is not private")
	}
	return root, nil
}

// Finished operations release their directory, so only commands in progress and
// recent unknown outcomes count. At the limit new commands run without a worker.
const maxWorkerOperationDirectories = 128

const workerCapacityLock = ".capacity.lock"

func reserveWorkerOperationStorage(base, op string) error {
	if err := os.MkdirAll(base, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil || info.Mode().Perm() != 0700 {
		return errors.New("worker journal is not private")
	}
	guard, err := root.OpenFile(workerCapacityLock, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer guard.Close()
	if err = syscall.Flock(int(guard.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if item, err := root.Stat(op); err == nil {
		if !item.IsDir() || item.Mode().Perm() != 0700 {
			return errors.New("invalid worker directory")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	items, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	if live := len(workerOperationNames(items)); live >= maxWorkerOperationDirectories {
		return errors.New("detached worker capacity exhausted")
	}
	return root.Mkdir(op, 0700)
}

func tryLockDetachedWorker(root *os.Root) (*os.File, error) {
	f, err := root.OpenFile("worker.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func lockDetachedWorker(ctx context.Context, root *os.Root) (*os.File, error) {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		f, err := tryLockDetachedWorker(root)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return f, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// Called while the original execution lease is held, after the immutable
// staged intent is durable and before calling the supervisor.
func (s *Server) bindDetachedOperation(planned workerRunIdentity, deadline time.Time) error {
	if _, err := workerFrameAAD(workerIntentFrame, planned); err != nil {
		return err
	}
	location, _, valid := operationAddress(planned.Operation)
	if !valid {
		return errors.New("invalid worker operation identity")
	}
	bound := false
	// A power cut may bring back the slot without this mark. The command then
	// reads as unknown, which is all that is known without the mark too.
	err := s.rewriteOperationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		for i, r := range b.Slots {
			if r.Key != planned.Operation || r.Job != planned.Job || r.Expires != 0 {
				continue
			}
			if r.Worker != nil {
				return false, errors.New("worker reservation already bound")
			}
			b.Slots[i].Worker = &workerReservation{PreparedUnit: planned, StartDeadline: deadline.UnixNano()}
			bound = true
			return true, nil
		}
		return false, nil
	}, replaceWholeFile)
	if err == nil && !bound {
		return errors.New("original execution lease was not reserved")
	}
	return err
}

// unbindDetachedOperation returns a fenced, never started operation to the
// ordinary path. The caller still holds the original execution lease.
func (s *Server) unbindDetachedOperation(planned workerRunIdentity) error {
	location, _, valid := operationAddress(planned.Operation)
	if !valid {
		return errors.New("invalid worker operation identity")
	}
	released := false
	err := s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		for i, r := range b.Slots {
			if r.Key == planned.Operation && r.Job == planned.Job && r.Expires == 0 && r.Worker != nil && r.Worker.PreparedUnit == planned {
				b.Slots[i].Worker, released = nil, true
				return true, nil
			}
		}
		return false, nil
	})
	if err == nil && !released {
		err = errors.New("worker reservation not found")
	}
	return err
}

func (s *Server) reconcileDetachedOperation(record operationRecord, now time.Time) (workerTerminalPayload, workerRecovery, error) {
	var empty workerTerminalPayload
	plan := record.Worker.PreparedUnit
	if plan.Operation != record.Key || plan.Job != record.Job || record.Worker.StartDeadline <= 0 {
		return empty, workerOutcomeUnknown, errors.New("invalid worker journal reservation")
	}
	if boot, err := currentWorkerBoot(); err == nil && boot != plan.Boot {
		payload, state := s.reconcileAfterReboot(plan)
		return payload, state, nil
	}
	root, err := s.openWorkerOperationStorage(plan.Operation, false)
	if err != nil {
		return empty, workerOutcomeUnknown, err
	}
	defer root.Close()
	a, err := s.handoffCipher()
	if err != nil {
		return empty, workerOutcomeUnknown, err
	}
	claim, err := readDetachedLaunchClaim(root, a, plan)
	if err == nil && claim.Abandoned {
		return empty, workerNeverStarted, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return empty, workerOutcomeUnknown, err
	}
	if err == nil {
		actual := plan
		actual.Invocation = claim.Invocation
		if payload, e := s.readDetachedWorkerTerminal(root, actual); e == nil {
			return payload, workerReplayTerminal, nil
		} else if !os.IsNotExist(e) {
			return empty, workerOutcomeUnknown, e
		}
	}
	f, lockErr := tryLockDetachedWorker(root)
	if errors.Is(lockErr, syscall.EWOULDBLOCK) {
		if _, err := currentWorkerBoot(); err != nil {
			return empty, workerOutcomeUnknown, err
		}
		return empty, workerAwaitRunning, nil
	}
	if lockErr != nil {
		return empty, workerOutcomeUnknown, lockErr
	}
	defer f.Close()
	// The worker publishes the terminal before dropping its kernel lease.
	// Reread under that lease to cover a completion concurrent with recovery.
	claim, err = readDetachedLaunchClaim(root, a, plan)
	if err == nil && !claim.Abandoned {
		actual := plan
		actual.Invocation = claim.Invocation
		if payload, e := s.readDetachedWorkerTerminal(root, actual); e == nil {
			return payload, workerReplayTerminal, nil
		} else if !os.IsNotExist(e) {
			return empty, workerOutcomeUnknown, e
		}
		return empty, workerOutcomeUnknown, nil
	}
	if os.IsNotExist(err) && now.UnixNano() < record.Worker.StartDeadline {
		return empty, workerAwaitRunning, nil
	}
	if err == nil {
		return empty, workerNeverStarted, nil // abandoned while this check ran
	}
	if !os.IsNotExist(err) {
		return empty, workerOutcomeUnknown, err
	}
	// A failure here means that another writer won: read its claim next time.
	if err = fenceDetachedWorkerLaunch(root, a, plan); err != nil {
		if os.IsExist(err) {
			return empty, workerAwaitRunning, nil
		}
		return empty, workerOutcomeUnknown, err
	}
	return empty, workerNeverStarted, nil
}

// reconcileAfterReboot decides about a worker that ended with its machine. The
// disk may have lost any of its records, so a missing one proves nothing.
func (s *Server) reconcileAfterReboot(plan workerRunIdentity) (workerTerminalPayload, workerRecovery) {
	var empty workerTerminalPayload
	root, err := s.openWorkerOperationStorage(plan.Operation, false)
	if err != nil {
		return empty, workerOutcomeUnknown
	}
	defer root.Close()
	a, err := s.handoffCipher()
	if err != nil {
		return empty, workerOutcomeUnknown
	}
	claim, err := readDetachedLaunchClaim(root, a, plan)
	if err != nil {
		return empty, workerOutcomeUnknown
	}
	if claim.Abandoned {
		return empty, workerNeverStarted
	}
	plan.Invocation = claim.Invocation
	payload, err := s.readDetachedWorkerTerminal(root, plan)
	if err != nil {
		return empty, workerOutcomeUnknown
	}
	return payload, workerReplayTerminal
}

func (s *Server) findBoundDetachedOperation(op, job string) (workerRunIdentity, error) {
	location, _, valid := operationAddress(op)
	var plan workerRunIdentity
	if !valid {
		return plan, errors.New("invalid worker operation identity")
	}
	err := s.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
		for _, r := range b.Slots {
			if r.Key == op && r.Job == job && r.Expires == 0 && r.Worker != nil {
				plan = r.Worker.PreparedUnit
				return false, nil
			}
		}
		return false, nil
	})
	if err == nil && plan.Operation == "" {
		err = errors.New("active worker reservation not found")
	}
	return plan, err
}
