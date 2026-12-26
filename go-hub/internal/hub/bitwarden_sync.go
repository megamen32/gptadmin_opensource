package hub

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/bitwarden"
)

// Effects of the Bitwarden sync. One goroutine, started only when
// GPTADMIN_BITWARDEN_SECRET is set, runs a round every minute on the writer
// node. The rules are in bitwarden_plan.go, bitwarden_apply.go and
// bitwarden_access.go; the round itself is in bitwarden_sync_round.go.

const (
	bitwardenInterval        = time.Minute
	bitwardenDeviceID        = "5d0c6a1e-7b2f-4c3d-8e9a-1f2b3c4d5e6f"
	bitwardenDefaultIdentity = "https://identity.bitwarden.com"
	bitwardenDefaultAPI      = "https://api.bitwarden.com"
)

// bitwardenSync holds the state of the sync. Fields after mu belong to the
// round, which only the loop goroutine runs. The status fields are read by
// secret_status under mu.
type bitwardenSync struct {
	kick chan struct{}

	mu      sync.Mutex
	lastErr string
	lastOK  time.Time
	logged  string

	token        bitwarden.Token
	hasToken     bool
	lastRevision int64
	lastFull     time.Time
	missing      map[string]int
	backoff      time.Duration
	nextTry      time.Time
}

func newBitwardenSync() *bitwardenSync {
	return &bitwardenSync{kick: make(chan struct{}, 1), missing: map[string]int{}}
}

// bitwardenWriter is true on the node that owns the secret state. It is the
// same rule as for signed connection rights, without the OAuth secret.
func (s *Server) bitwardenWriter() bool {
	return !s.authContinuityEnabled() || s.effectiveAuthMode() == "writer"
}

// startBitwardenSync is called with the membership loops. It does nothing
// unless the setting is set.
func (s *Server) startBitwardenSync() {
	if s.cfg.BitwardenSecretRef == "" {
		return
	}
	s.bitwarden = newBitwardenSync()
	s.membershipDone.Add(1)
	go s.bitwardenSyncLoop()
}

func (s *Server) bitwardenSyncLoop() {
	defer s.membershipDone.Done()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-s.membershipStop:
			cancel()
		case <-ctx.Done():
		}
	}()
	ticker := time.NewTicker(bitwardenInterval)
	defer ticker.Stop()
	for {
		s.runBitwardenRound(ctx, time.Now())
		select {
		case <-s.membershipStop:
			return
		case <-ticker.C:
		case <-s.bitwarden.kick:
		}
	}
}

// kickBitwardenSync asks for a round soon, for example after a promote. It never blocks.
func (s *Server) kickBitwardenSync() {
	if b := s.bitwarden; b != nil {
		select {
		case b.kick <- struct{}{}:
		default:
		}
	}
}

// runBitwardenRound runs one round when this node is the writer and the
// backoff allows it. Off the writer it forgets the token and the missing counts.
func (s *Server) runBitwardenRound(ctx context.Context, now time.Time) {
	b := s.bitwarden
	if b == nil {
		return
	}
	if !s.bitwardenWriter() {
		b.hasToken, b.token, b.missing = false, bitwarden.Token{}, map[string]int{}
		return
	}
	if now.Before(b.nextTry) {
		return
	}
	changes, err := s.bitwardenRoundOnce(ctx, now)
	s.finishBitwardenRound(now, changes, err)
}

// finishBitwardenRound records the outcome, logs when the text changes, and
// writes an audit line only when the store changed.
func (s *Server) finishBitwardenRound(now time.Time, changes map[string]int, err error) {
	b := s.bitwarden
	text := ""
	if err != nil {
		text = err.Error()
	}
	b.mu.Lock()
	b.lastErr = text
	if err == nil {
		b.lastOK = now
	}
	changed := text != b.logged
	b.logged = text
	b.mu.Unlock()

	if err == nil {
		b.backoff, b.nextTry = 0, time.Time{}
	} else if !errors.Is(err, errBitwardenAccess) {
		// A refused sign-in waits as well, so that a wrong key does not lock the account.
		b.backoff = nextBackoff(b.backoff)
		b.nextTry = now.Add(b.backoff)
	}
	if err != nil && changed {
		log.Printf("bitwarden sync: %s", text)
	}
	if len(changes) > 0 {
		fields := make(map[string]any, len(changes))
		for kind, n := range changes {
			fields[kind] = n
		}
		log.Printf("bitwarden sync: %v", fields)
		s.addSecurityAudit("bitwarden_sync", fields)
	}
}

// bitwardenStatusFor is the bitwarden_sync part of secret_status. It holds
// the last error and time, never the reference of the access secret.
func (s *Server) bitwardenStatusFor() map[string]any {
	b := s.bitwarden
	if s.cfg.BitwardenSecretRef == "" || b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return bitwardenStatusAnswer(true, b.lastErr, b.lastOK)
}

func (s *Server) bitwardenClient() bitwarden.Client {
	return bitwarden.Client{
		HTTP:        &http.Client{},
		IdentityURL: firstNonEmpty(s.cfg.BitwardenIdentityURL, bitwardenDefaultIdentity),
		APIURL:      firstNonEmpty(s.cfg.BitwardenAPIURL, bitwardenDefaultAPI),
		DeviceID:    bitwardenDeviceID,
	}
}

// bitwardenCall runs fn with a token. It logs in when there is no token, and
// once more when the server answers 401.
func (s *Server) bitwardenCall(ctx context.Context, c bitwarden.Client, acc bitwardenAccess, fn func(bitwarden.Token) error) error {
	b := s.bitwarden
	if !b.hasToken {
		if err := b.login(ctx, c, acc); err != nil {
			return err
		}
	}
	err := fn(b.token)
	if !isUnauthorized(err) {
		return err
	}
	b.hasToken = false
	if err := b.login(ctx, c, acc); err != nil {
		return err
	}
	return fn(b.token)
}

func (b *bitwardenSync) login(ctx context.Context, c bitwarden.Client, acc bitwardenAccess) error {
	tok, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
	if err != nil {
		return err
	}
	b.token, b.hasToken = tok, true
	return nil
}

func isUnauthorized(err error) bool {
	var httpErr *bitwarden.HTTPError
	return errors.As(err, &httpErr) && httpErr.Status == http.StatusUnauthorized
}

// systemValue returns the value of a ready secret for the hub itself. It
// ignores the owner, and it is used only for the access secret of the sync.
func (s *SecretStore) systemValue(ref string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.requests[ref]
	if !ok || r.Status != "ready" {
		return "", ErrSecretNotFound
	}
	return s.decryptRecord(ref)
}
