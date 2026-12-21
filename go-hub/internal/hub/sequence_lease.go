package hub

import (
	"crypto/ed25519"
	"os"
	"strings"
	"time"
)

// The digest covers the exact approved inventory, verifier, generation,
// restore epoch, manifest and queue identity, not just the domain name.
type sequenceLeaseApproval struct {
	registration, boot string
	key                ed25519.PublicKey
}

type sequenceLeasePin struct {
	file     os.FileInfo
	lease    SequenceOwnerLease
	deadline time.Time
}

func (p sequenceLeasePin) live(now time.Time) bool {
	return p.lease.IssuedAt <= now.Unix() && now.Unix() < p.lease.ExpiresAt && now.Before(p.deadline)
}

// A renewal must be observed before the old grant lapses. Never bridge an
// unobserved gap or reset elapsed monotonic time after a wall-clock rollback.
func sequenceLeaseDeadline(a sequenceLeaseApproval, prior sequenceLeasePin, next SequenceOwnerLease, now time.Time) (time.Time, bool) {
	if next.RegistrationSHA256 != a.registration || next.BootID != a.boot || next.IssuedAt <= 0 ||
		next.IssuedAt > now.Unix() || next.ExpiresAt <= now.Unix() || len(a.key) != ed25519.PublicKeySize ||
		!ed25519.Verify(a.key, next.SigningBytes(), next.Signature) {
		return time.Time{}, false
	}
	end := time.Unix(next.ExpiresAt, 0)
	deadline := now.Add(end.Sub(now))
	if prior.file != nil {
		if !prior.live(now) || next.IssuedAt <= prior.lease.IssuedAt || next.ExpiresAt <= prior.lease.ExpiresAt {
			return time.Time{}, false
		}
		limit := prior.deadline.Add(end.Sub(time.Unix(prior.lease.ExpiresAt, 0)))
		if limit.Before(deadline) {
			deadline = limit
		}
	}
	return deadline, now.Before(deadline)
}

// The controller publishes a new root-owned inode by atomic rename. A write
// to the pinned inode is never a renewal, even if the bytes still verify.
func loadSequenceLease(path string, a sequenceLeaseApproval, prior sequenceLeasePin) (sequenceLeasePin, bool) {
	var denied sequenceLeasePin
	if !trustedSequencePath(path) {
		return denied, false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return denied, false
	}
	if prior.file != nil && os.SameFile(prior.file, info) {
		return prior, sameSequenceMetadata(prior.file, info) && prior.live(time.Now())
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(string(boot)) != a.boot {
		return denied, false
	}
	var next SequenceOwnerLease
	if _, err := sequenceReadDocument(path, authorityHandoffBudget, &next); err != nil {
		return denied, false
	}
	deadline, ok := sequenceLeaseDeadline(a, prior, next, time.Now())
	if !ok || !trustedSequencePath(path) {
		return denied, false
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, after) || !sameSequenceMetadata(info, after) {
		return denied, false
	}
	pin := sequenceLeasePin{info, next, deadline}
	now := time.Now()
	return pin, pin.live(now) && (prior.file == nil || prior.live(now))
}
