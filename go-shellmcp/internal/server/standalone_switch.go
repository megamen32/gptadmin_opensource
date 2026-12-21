package server

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"time"
)

// A previously reserved operation cannot be repurposed as a handoff. All
// standalone reservations and this read share the executor authority lock.
func (s *Server) checkStandaloneSwitch(id string) error {
	expiry, err := dispatchExpiry(id)
	if err != nil || expiry <= time.Now().Unix() || !safeReceiptID(id) {
		return errStandaloneDuplicate
	}
	if s.cfg.OutboxDir != "" {
		for _, dir := range []string{s.cfg.OutboxDir, outboxDeadDir(s.cfg.OutboxDir)} {
			if _, err := os.Lstat(filepath.Join(dir, id+".json")); !os.IsNotExist(err) {
				if err != nil {
					return err
				}
				return errStandaloneDuplicate
			}
		}
	}
	key := sha256.Sum256([]byte(id))
	return s.withDispatchBucket(key[0], false, func(b *dispatchBucket) (bool, error) {
		_, seen := b.Claims[hex.EncodeToString(key[:])]
		if seen || expiry <= max(b.Clock, time.Now().Unix()) || b.V1.match(key, false) {
			return false, errStandaloneDuplicate
		}
		if len(b.ACKs) != 0 {
			w := &b.ACKs[ackWindowIndex(expiry)]
			if expiry <= w.Until && w.Bits.match(key, false) {
				return false, errStandaloneDuplicate
			}
		}
		return false, nil
	})
}
