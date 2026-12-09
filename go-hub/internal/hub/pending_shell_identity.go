package hub

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Identity fields every pending or approved shell agent exposes. The order is
// the report order of the missing reason.
var shellIdentityStringFields = []string{"hostname", "os", "arch", "git_commit"}

var shellIdentityIntFields = []string{"cores", "mem_mb", "build_version"}

// shellIdentityView projects the identity an agent announced. Every field is
// always present, and an absent value is reported with an explicit reason.
func shellIdentityView(meta map[string]any) map[string]any {
	view := map[string]any{}
	missing := []string{}
	for _, key := range shellIdentityStringFields {
		value := firstString(meta, key)
		view[key] = redactPublicMetadata(value)
		if value == "" {
			missing = append(missing, key)
		}
	}
	for _, key := range shellIdentityIntFields {
		value := intFromAny(meta[key])
		view[key] = value
		if value <= 0 {
			missing = append(missing, key)
		}
	}
	view["identity_unknown"] = len(missing) > 0
	view["missing_reason"] = ""
	if len(missing) > 0 {
		view["missing_reason"] = redactPublicMetadata(firstNonEmpty(firstString(meta, "identity_missing_reason"), fmt.Sprintf("%s not reported by the agent", strings.Join(missing, ", "))))
	}
	return view
}

// mergeShellIdentity fills only the identity fields the agent has not
// announced yet. An announced value is never replaced, so a fresh heartbeat
// cannot lose to an older announcement of the same executor.
func mergeShellIdentity(dst, src map[string]any) {
	for _, key := range shellIdentityStringFields {
		if firstString(dst, key) != "" {
			continue
		}
		if value := firstString(src, key); value != "" {
			dst[key] = value
		}
	}
	for _, key := range shellIdentityIntFields {
		if intFromAny(dst[key]) > 0 {
			continue
		}
		if value := intFromAny(src[key]); value > 0 {
			dst[key] = value
		}
	}
}

// Reuse a member's executor_meta only when its enrolled device matches the
// pending ShellMCP's physical identity. The caller holds s.mu.
func (s *Server) executorMetaForTargetLocked(agentID string, pin shellRefreshPin) map[string]any {
	enrollment, err := s.executorEnrollmentLocked(agentID)
	if err != nil || enrollment == nil || !enrollment.bound() ||
		enrollment.LocalID != pin.id || enrollment.LocalFingerprint != pin.fingerprint {
		return nil
	}
	return enrollment.ExecutorMeta
}

func recordShellIdentity(meta map[string]any, reason string) {
	delete(meta, "identity_missing_reason")
	view := shellIdentityView(meta)
	meta["identity_unknown"] = view["identity_unknown"]
	missing := firstString(view, "missing_reason")
	if missing != "" && reason != "" {
		missing = reason + "; " + missing
	}
	meta["identity_missing_reason"] = missing
}

func syncShellIdentityRecord(meta, previous map[string]any) {
	old := cloneMap(previous)
	delete(old, "identity_missing_reason")
	recordShellIdentity(meta, "")
	if meta["identity_missing_reason"] == shellIdentityView(old)["missing_reason"] && previous["identity_unknown"] == true {
		meta["identity_missing_reason"] = previous["identity_missing_reason"]
	}
}

type shellRefreshPin struct{ id, key, fingerprint, credentialHash string }

func pendingShellPin(agent *Agent) shellRefreshPin {
	if agent == nil || agent.Kind != "virtual_shell" {
		return shellRefreshPin{}
	}
	meta := agent.Meta
	return shellRefreshPin{firstString(meta, "server_id"), firstString(meta, "public_key"), firstString(meta, "fingerprint"), firstString(meta, shellTokenHashMetaKey)}
}

type pendingShellRefresh struct {
	pin       shellRefreshPin
	wake      chan struct{}
	done      chan struct{}
	challenge string
	issued    bool
	values    map[string]any
}

func (s *Server) boundShellRefreshCredentialLocked(r *http.Request, target string) bool {
	return s.pendingShellEnrollmentAllowedLocked(strings.TrimPrefix(target, "shell:"), r) ||
		r.Context().Value(attestedVoterKey{}) == target || r.Context().Value(memberExecutorKey{}) == target
}

func (s *Server) shellRefreshAuthorizedLocked(r *http.Request, target string, pin shellRefreshPin) bool {
	q := r.URL.Query()
	if pin.id == "" || pin.key == "" || pin.fingerprint == "" ||
		q.Get("server_id") != pin.id || q.Get("public_key") != pin.key || q.Get("fingerprint") != pin.fingerprint {
		return false
	}
	if s.boundShellRefreshCredentialLocked(r, target) {
		return true
	}
	// Shared credentials authenticate the transport only. The reply must
	// additionally prove possession of the registered device key.
	id, fingerprint := executorPollIdentity(r)
	return id == pin.id && fingerprint == pin.fingerprint && s.cfg.ShellToken != "" && tokenMatches(r, s.cfg.ShellToken)
}

// The pending response carries only an identity challenge and never enters
// the job lease path. An opted-in active poll is the proof of presence.
func (s *Server) pendingShellPollLocked(r *http.Request, target string, timeout time.Duration) map[string]any {
	response := map[string]any{"server_id": target, "status": "awaiting_approval"}
	agent := s.agents[target]
	pin := pendingShellPin(agent)
	if agent == nil || agent.Status != "awaiting_approval" || timeout <= 0 || r.URL.Query().Get("identity_refresh") != "1" || s.pendingShellRefreshes[target] != nil ||
		!s.shellRefreshAuthorizedLocked(r, target, pin) {
		return response
	}
	probe := &pendingShellRefresh{pin: pin, wake: make(chan struct{}), done: make(chan struct{})}
	if s.pendingShellRefreshes == nil {
		s.pendingShellRefreshes = make(map[string]*pendingShellRefresh)
	}
	s.pendingShellRefreshes[target] = probe
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	s.mu.Unlock()
	select {
	case <-probe.wake:
	case <-ctx.Done():
	}
	s.mu.Lock()
	agent = s.agents[target]
	if ctx.Err() == nil && probe.challenge != "" && s.pendingShellRefreshes[target] == probe &&
		agent != nil && agent.Status == "awaiting_approval" && pendingShellPin(agent) == pin && s.shellRefreshAuthorizedLocked(r, target, pin) {
		probe.issued = true
		response["identity_challenge"] = probe.challenge
	} else if s.pendingShellRefreshes[target] == probe {
		delete(s.pendingShellRefreshes, target)
		close(probe.done)
	}
	return response
}

func (s *Server) acceptShellIdentityReplyLocked(r *http.Request, target, challenge string) bool {
	probe, agent := s.pendingShellRefreshes[target], s.agents[target]
	if probe == nil || !probe.issued || probe.challenge != challenge || probe.values != nil ||
		agent == nil || agent.Status != "awaiting_approval" || pendingShellPin(agent) != probe.pin ||
		!s.shellRefreshAuthorizedLocked(r, target, probe.pin) {
		return false
	}
	q := r.URL.Query()
	if !s.boundShellRefreshCredentialLocked(r, target) && !verifyShellIdentitySignature(r, probe.pin.key) {
		return false
	}
	values := make(map[string]any)
	for _, key := range shellIdentityStringFields {
		if value := strings.TrimSpace(q.Get(key)); value != "" && len(value) <= 256 && !strings.ContainsAny(value, "\x00\r\n") {
			values[key] = value
		}
	}
	for _, key := range shellIdentityIntFields {
		if value := intFromString(q.Get(key)); value > 0 && value <= 1e9 {
			values[key] = value
		}
	}
	probe.values = values
	close(probe.done)
	return true
}

func verifyShellIdentitySignature(r *http.Request, key string) bool {
	q := r.URL.Query()
	publicKey, keyErr := base64.RawURLEncoding.DecodeString(key)
	signature, sigErr := base64.RawURLEncoding.DecodeString(q.Get("identity_signature"))
	q.Del("identity_signature")
	return keyErr == nil && len(publicKey) == ed25519.PublicKeySize && sigErr == nil &&
		ed25519.Verify(publicKey, []byte("gptadmin-shell-identity-v1\n"+q.Encode()), signature)
}

func (s *Server) waitForShellIdentityLocked(r *http.Request, target string, pin shellRefreshPin) (map[string]any, string) {
	probe := s.pendingShellRefreshes[target]
	if probe == nil || probe.pin != pin {
		return nil, "no connected agent with authenticated identity refresh"
	}
	if probe.challenge == "" {
		probe.challenge = rand.Text()
		close(probe.wake)
	}
	ctx := context.Background()
	if r != nil {
		ctx = r.Context()
	}
	deadline, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	s.mu.Unlock()
	select {
	case <-probe.done:
	case <-deadline.Done():
	}
	s.mu.Lock()
	if s.pendingShellRefreshes[target] == probe {
		delete(s.pendingShellRefreshes, target)
	}
	if probe.values != nil {
		return probe.values, "authenticated identity reply was incomplete"
	}
	return nil, "connected agent did not return an authenticated identity reply in time"
}
