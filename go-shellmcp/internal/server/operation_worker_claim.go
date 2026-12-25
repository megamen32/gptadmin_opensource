//go:build linux || darwin

package server

import (
	"crypto/cipher"
	"encoding/json"
	"errors"
	"os"
)

// An abandoned launch and an actual invocation compete for the same
// immutable claim. If reconciliation fences an expired ambiguous launch,
// a service that starts late cannot produce a side effect.
type detachedLaunchClaim struct {
	Invocation string
	Abandoned  bool
}

func commitDetachedWorkerClaim(root *os.Root, a cipher.AEAD, actual workerRunIdentity) error {
	if !actual.complete() {
		return errors.New("unverified worker invocation")
	}
	planned := actual
	planned.Invocation = ""
	return putDetachedLaunchClaim(root, a, planned, detachedLaunchClaim{Invocation: actual.Invocation})
}

func fenceDetachedWorkerLaunch(root *os.Root, a cipher.AEAD, planned workerRunIdentity) error {
	// The caller must first observe the planned admission deadline or explicit
	// cancellation. This is only the first-writer fence, not a deadline policy.
	return putDetachedLaunchClaim(root, a, planned, detachedLaunchClaim{Abandoned: true})
}

func putDetachedLaunchClaim(root *os.Root, a cipher.AEAD, planned workerRunIdentity, claim detachedLaunchClaim) error {
	raw, err := json.Marshal(claim)
	if err != nil {
		return err
	}
	frame, err := sealWorkerFrame(a, workerLaunchFrame, planned, raw)
	if err != nil {
		return err
	}
	return commitWorkerFrame(root, "launch.sealed", frame)
}

func readDetachedLaunchClaim(root *os.Root, a cipher.AEAD, planned workerRunIdentity) (detachedLaunchClaim, error) {
	var claim detachedLaunchClaim
	frame, err := readWorkerFrame(root, "launch.sealed")
	if err != nil {
		return claim, err
	}
	plain, err := openWorkerFrame(a, workerLaunchFrame, planned, frame)
	if err != nil {
		return claim, err
	}
	defer clear(plain)
	if err = json.Unmarshal(plain, &claim); err != nil {
		return claim, err
	}
	if claim.Abandoned == (claim.Invocation != "") || len(claim.Invocation) > 128 {
		return detachedLaunchClaim{}, errors.New("invalid worker launch claim")
	}
	return claim, nil
}
