package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const nodeBearerAdmissionPath = "/admin/api/nodes/bearer-admission"

// Concurrent writer verifications a reader runs. Eight starved under load
// (admission_capacity), so cold calls failed while the writer was merely slow.
const nodeBearerAdmissionSlotCount = 32
const nodeBearerAdmissionLimit = 32 << 10

type nodeBearerAdmission struct {
	WriterID        string         `json:"writer_id"`
	Generation      uint64         `json:"generation"`
	AuthorityDigest string         `json:"authority_digest"`
	TokenDigest     string         `json:"token_digest"`
	Claims          map[string]any `json:"claims"`
}

type nodeBearerUnavailableReason string

const (
	nodeBearerReasonUnspecified  nodeBearerUnavailableReason = "unspecified"
	nodeBearerReasonState        nodeBearerUnavailableReason = "state_not_ready"
	nodeBearerReasonCapacity     nodeBearerUnavailableReason = "admission_capacity"
	nodeBearerReasonTimeout      nodeBearerUnavailableReason = "timeout"
	nodeBearerReasonTransport    nodeBearerUnavailableReason = "transport"
	nodeBearerReasonWriterStatus nodeBearerUnavailableReason = "writer_status"
	nodeBearerReasonProof        nodeBearerUnavailableReason = "proof_validation"
	nodeBearerReasonSource       nodeBearerUnavailableReason = "control_source_mismatch"
	nodeBearerReasonGeneration   nodeBearerUnavailableReason = "snapshot_generation_mismatch"
)

type nodeBearerAdmissionError struct {
	unavailable     bool
	offlineEligible bool
	reason          nodeBearerUnavailableReason
	cause           string
}

func nodeBearerAuthDeniedAuditFields(err error) map[string]any {
	if fields := nodeBearerUnavailableAuditFields(err); fields != nil {
		return fields
	}
	return map[string]any{"reason": err.Error()}
}

func nodeBearerUnavailableAuditFields(err error) map[string]any {
	reason, ok := nodeBearerUnavailableReasonCode(err)
	if !ok {
		return nil
	}
	fields := map[string]any{"unavailable_reason": reason}
	var failure *nodeBearerAdmissionError
	if errors.As(err, &failure) && failure.cause != "" {
		fields["unavailable_cause"] = failure.cause
	}
	return fields
}

func nodeBearerUnavailableReasonCode(err error) (string, bool) {
	var failure *nodeBearerAdmissionError
	if !errors.As(err, &failure) || !failure.unavailable {
		return "", false
	}
	switch failure.reason {
	case nodeBearerReasonState, nodeBearerReasonCapacity, nodeBearerReasonTimeout,
		nodeBearerReasonTransport, nodeBearerReasonWriterStatus, nodeBearerReasonProof,
		nodeBearerReasonSource, nodeBearerReasonGeneration:
		return string(failure.reason), true
	default:
		return string(nodeBearerReasonUnspecified), true
	}
}

func (e *nodeBearerAdmissionError) Error() string {
	if e.unavailable {
		return "enrolled writer bearer admission unavailable"
	}
	return "enrolled writer rejected bearer"
}

func validNodeAdmissionToken(token string) bool {
	return token != "" && len(token) <= 16<<10 && !strings.ContainsAny(token, "\r\n\x00")
}

func newNodeBearerAdmissionClient(pin string) *http.Client {
	transport := newNodeDialTransport(pin)
	if transport == nil {
		transport = http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
	}
	transport.MaxConnsPerHost = nodeBearerAdmissionSlotCount
	transport.MaxIdleConnsPerHost = 8
	transport.ResponseHeaderTimeout = 5 * time.Second
	transport.IdleConnTimeout = 20 * time.Second // below common proxy keep-alive, so pooled connections are not reused while dead
	return &http.Client{Transport: transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Existing enrolled nodes may ask their pinned writer to verify an original
// bearer. No signing key, replacement token or execution travels this route.
func (s *Server) nodeBearerAdmissionHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]any{"detail": "POST required"})
		return
	}
	if s.effectiveAuthMode() != "writer" {
		writeJSON(w, 409, map[string]any{"detail": "writer required"})
		return
	}
	member := s.nodeMemberAuth(r)
	if member == nil {
		writeJSON(w, 401, map[string]any{"detail": "node credential required", "next_step": secretCredentialHint})
		return
	}
	waitForLease := s.ordered != nil && (member.State == nodeStateOffline ||
		(member.State == nodeStateReady && !member.LeaseExpires.After(s.now())))
	if !waitForLease && (member.State != nodeStateReady || !member.LeaseExpires.After(s.now())) {
		writeJSON(w, 403, map[string]any{"detail": "ready enrolled node required"})
		return
	}
	// A slow enrolled caller must not hold an admission slot indefinitely.
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "bounded admission read unavailable"})
		return
	}
	defer controller.SetReadDeadline(time.Time{})
	select {
	case s.nodeBearerAdmissionSlots <- struct{}{}:
		defer func() { <-s.nodeBearerAdmissionSlots }()
	default:
		writeNodeBearerUnavailable(w, &nodeBearerAdmissionError{unavailable: true, reason: nodeBearerReasonCapacity})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, nodeBearerAdmissionLimit+1))
	if err != nil || len(raw) > nodeBearerAdmissionLimit {
		writeJSON(w, 400, map[string]any{"detail": "bounded admission body required"})
		return
	}
	var input struct {
		Token string `json:"token"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF || !validNodeAdmissionToken(input.Token) {
		writeJSON(w, 400, map[string]any{"detail": "invalid admission token"})
		return
	}
	// Leases are local to each writer. Wait inside the bounded admission pool
	// for this member's heartbeat, never borrowing the previous writer's lease.
	if waitForLease {
		ctx, cancel := context.WithTimeout(r.Context(), orderedIngressBudget)
		defer cancel()
		for delay := 25 * time.Millisecond; ; delay = min(delay*2, 200*time.Millisecond) {
			select {
			case <-ctx.Done():
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "member heartbeat pending"})
				return
			case <-time.After(delay):
			}
			fresh := s.nodeMemberAuth(r)
			if fresh == nil || fresh.NodeID != member.NodeID || (fresh.State != nodeStateReady && fresh.State != nodeStateOffline) {
				writeJSON(w, http.StatusForbidden, map[string]any{"detail": "ready enrolled node required"})
				return
			}
			if fresh.State == nodeStateReady && fresh.LeaseExpires.After(s.now()) {
				break
			}
		}
		if s.effectiveAuthMode() != "writer" {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "writer required"})
			return
		}
	}
	data, status := s.nodeBearerAdmissionResult(r, input.Token)
	if status != http.StatusOK {
		writeJSON(w, status, map[string]any{"detail": "scoped writer bearer admission rejected or unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(data))
}

// Consume ordinary MCP auth responses locally, releasing the generation gate
// before any client response write. No response or claims are cached.
type nodeAdmissionAuthWriter struct {
	header http.Header
	status int
}

func (w *nodeAdmissionAuthWriter) Header() http.Header { return w.header }
func (w *nodeAdmissionAuthWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *nodeAdmissionAuthWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(data), nil
}

func (s *Server) nodeBearerAdmissionResult(r *http.Request, token string) ([]byte, int) {
	// Node endpoints bypass the general generation gate for bootstrap. Verify
	// admission against a coherent generation copy WITHOUT holding the gate:
	// authMu.RLock previously spanned both slot reads and mcpAuth, so one slow
	// admission stalled authority writers and queued sibling admissions
	// behind it during fan-out. Slot files are double-buffered; the state is
	// copied under a brief RLock and re-verified after authentication.
	s.authMu.RLock()
	s.mu.Lock()
	state := s.authState
	initialized := s.authInitialized
	s.mu.Unlock()
	s.authMu.RUnlock()
	bundle, readErr := s.readAuthSlot(state)
	if !initialized || state.Pending || state.Generation == 0 || readErr != nil {
		return nil, http.StatusServiceUnavailable
	}
	// Match the exact control snapshot sent to readers, which intentionally
	// excludes legacy/control credentials even when the writer retains them.
	bundle.WriterID = s.memberControlSourceID(s.authLocalID)
	s.excludeSnapshotControlCredentials(&bundle)
	authorityDigest := authSnapshotDigest(bundle)
	origin := s.cfg.PublicOrigin
	if origin == "" {
		return nil, http.StatusServiceUnavailable
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, origin+"/mcp", nil)
	if err != nil {
		return nil, http.StatusServiceUnavailable
	}
	request.RemoteAddr = r.RemoteAddr
	request.Header.Set("Authorization", "Bearer "+token)
	// mcpAuth attaches authenticated claims and the existing profile. It
	// cannot delegate again because this endpoint exists only on a writer.
	w := &nodeAdmissionAuthWriter{header: make(http.Header)}
	if !s.mcpAuth(w, request) {
		return nil, w.status
	}
	claims, _ := request.Context().Value(authClaimsContextKey{}).(map[string]any)
	if len(claims) == 0 {
		return nil, http.StatusUnauthorized
	}
	s.authMu.RLock()
	s.mu.Lock()
	latest := s.authState
	s.mu.Unlock()
	s.authMu.RUnlock()
	if latest.Generation != state.Generation || latest.Digest != state.Digest {
		return nil, http.StatusServiceUnavailable
	}
	current, currentErr := s.readAuthSlot(latest)
	if currentErr != nil {
		return nil, http.StatusServiceUnavailable
	}
	current.WriterID = s.memberControlSourceID(s.authLocalID)
	s.excludeSnapshotControlCredentials(&current)
	if authSnapshotDigest(current) != authorityDigest {
		return nil, http.StatusServiceUnavailable
	}
	output := nodeBearerAdmission{WriterID: current.WriterID, Generation: state.Generation,
		AuthorityDigest: authorityDigest, TokenDigest: hashNodeSecret(token), Claims: claims}
	data, err := json.Marshal(output)
	if err != nil || len(data) > nodeBearerAdmissionLimit {
		return nil, http.StatusServiceUnavailable
	}
	return data, http.StatusOK
}

// The reader retains its own local profile/target/tool checks. The normal
// path delegates cryptographic verification to the enrolled writer. A trusted
// shared-signer reader may separately verify a JWT during a transport outage;
// it never falls back to unsigned claims or another credential/host.
func (s *Server) verifyNodeWriterBearer(r *http.Request, token string) (map[string]any, error) {
	if !validNodeAdmissionToken(token) {
		return s.verifyNodeWriterBearerAttempt(r, token, true)
	}
	s.mu.Lock()
	state := s.authState
	writerID := ""
	if s.nodeIdentity != nil {
		writerID = s.nodeIdentity.WriterID
	}
	s.mu.Unlock()
	key := nodeBearerCacheKey{tokenDigest: hashNodeSecret(token), writerID: writerID}
	if claims, ok := s.nodeBearerCache.lookup(s.now(), key, state.Generation, state.Digest); ok {
		return claims, nil
	}
	claims, err := s.verifyNodeWriterBearerAttempt(r, token, true)
	if err == nil {
		// Bind to the generation in force after verification (a refresh may have applied).
		s.mu.Lock()
		after := s.authState
		s.mu.Unlock()
		s.nodeBearerCache.store(s.now(), key, after.Generation, after.Digest, claims)
		return claims, nil
	}
	// Fail open: a token verified minutes ago stays valid while the writer is
	// unreachable. A rejection or a proof/source conflict is never overridden,
	// and a rejection also ends what was verified before it.
	if !nodeBearerUnavailable(err) {
		s.nodeBearerCache.forget(key)
	} else if staleServableFailure(err) {
		if cached, ok := s.nodeBearerCache.lookupStale(s.now(), key, state.Generation, state.Digest); ok {
			log.Printf("writer bearer admission unavailable; serving a recent verification (reason=%s)", staleFailureReason(err))
			return cached, nil
		}
	}
	return claims, err
}

// staleServableFailure reports failures that mean "the writer could not
// answer", as opposed to "the writer said no" or "the proof does not match".
func staleServableFailure(err error) bool {
	var failure *nodeBearerAdmissionError
	if !errors.As(err, &failure) || !failure.unavailable {
		return false
	}
	switch failure.reason {
	case nodeBearerReasonTransport:
		// Only a connection that was not made or was cut is an outage. A TLS or
		// protocol failure may be another host answering in the writer's place.
		switch failure.cause {
		case "", "refused", "dial", "reset", "closed":
			return true
		}
	case nodeBearerReasonTimeout, nodeBearerReasonCapacity, nodeBearerReasonWriterStatus:
		return true
	}
	return false
}

func staleFailureReason(err error) string {
	reason, _ := nodeBearerUnavailableReasonCode(err)
	return reason
}

func (s *Server) verifyNodeWriterBearerAttempt(r *http.Request, token string, mayRefresh bool) (map[string]any, error) {
	unavailable := func(reason nodeBearerUnavailableReason) *nodeBearerAdmissionError {
		return &nodeBearerAdmissionError{unavailable: true, reason: reason}
	}
	if !validNodeAdmissionToken(token) {
		return nil, &nodeBearerAdmissionError{}
	}
	s.mu.Lock()
	var identity nodeIdentity
	if s.nodeIdentity != nil {
		identity = *s.nodeIdentity
	}
	state := s.authState
	s.mu.Unlock()
	if identity.WriterID == "" || identity.WriterID != s.cfg.AuthSourceID || state.WriterID != identity.WriterID || state.Pending || state.Generation == 0 {
		return nil, unavailable(nodeBearerReasonState)
	}
	u, err := url.Parse(identity.WriterURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, unavailable(nodeBearerReasonState)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" || u.Hostname() == "localhost")) {
		return nil, unavailable(nodeBearerReasonState)
	}
	select {
	case s.nodeBearerAdmissionSlots <- struct{}{}:
	default:
		return nil, unavailable(nodeBearerReasonCapacity)
	}
	slotHeld := true
	releaseSlot := func() {
		if slotHeld {
			<-s.nodeBearerAdmissionSlots
			slotHeld = false
		}
	}
	defer releaseSlot()
	body, _ := json.Marshal(map[string]string{"token": token})
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	// Verification has no side effects, so one dead pooled keep-alive connection
	// (the writer side closed it while idle) is retried once on a fresh one. The
	// body stays replayable: HTTP/2 repeats a request that crossed a GOAWAY.
	var response *http.Response
	// err is declared above
	for attempt := 0; attempt < 2; attempt++ {
		request, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(identity.WriterURL, "/")+nodeBearerAdmissionPath, bytes.NewReader(body))
		if reqErr != nil {
			return nil, unavailable(nodeBearerReasonState)
		}
		request.Header.Set("Authorization", "Bearer "+identity.NodeKey)
		request.Header.Set("Content-Type", "application/json")
		response, err = s.nodeBearerAdmissionClient.Do(request)
		if err == nil || !staleAdmissionConnection(err) || ctx.Err() != nil {
			break
		}
		s.nodeBearerAdmissionClient.CloseIdleConnections()
	}
	if err != nil {
		// A failed certificate, TLS protocol error, or malformed peer response is
		// not an outage: never downgrade authentication after such failures.
		var dial *net.OpError
		connectionUnavailable := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &dial) && dial.Op == "dial")
		cause := nodeBearerTransportCause(err)
		if r.Context().Err() != nil || !connectionUnavailable {
			return nil, &nodeBearerAdmissionError{unavailable: true, reason: nodeBearerReasonTransport, cause: cause}
		}
		reason := nodeBearerReasonTransport
		if errors.Is(err, context.DeadlineExceeded) {
			reason, cause = nodeBearerReasonTimeout, ""
		}
		return nil, &nodeBearerAdmissionError{unavailable: true, offlineEligible: true, reason: reason, cause: cause}
	}
	defer response.Body.Close()
	if response.StatusCode == 401 || response.StatusCode == 403 {
		return nil, &nodeBearerAdmissionError{}
	}
	if response.StatusCode == http.StatusConflict {
		// The public writer address can return to this reader after ingress failover.
		return nil, &nodeBearerAdmissionError{unavailable: true, offlineEligible: true, reason: nodeBearerReasonWriterStatus}
	}
	if response.StatusCode != 200 {
		switch response.StatusCode {
		case http.StatusTooManyRequests:
			return nil, unavailable(nodeBearerReasonCapacity)
		case http.StatusGatewayTimeout, http.StatusRequestTimeout:
			return nil, unavailable(nodeBearerReasonTimeout)
		case http.StatusBadGateway:
			return nil, unavailable(nodeBearerReasonTransport)
		default:
			return nil, unavailable(nodeBearerReasonWriterStatus)
		}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, nodeBearerAdmissionLimit+1))
	if err != nil || len(data) > nodeBearerAdmissionLimit {
		return nil, unavailable(nodeBearerReasonProof)
	}
	var proof nodeBearerAdmission
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&proof) != nil || decoder.Decode(&struct{}{}) != io.EOF || proof.TokenDigest != hashNodeSecret(token) || len(proof.Claims) == 0 {
		return nil, unavailable(nodeBearerReasonProof)
	}
	if proof.WriterID != identity.WriterID {
		return nil, unavailable(nodeBearerReasonSource)
	}
	if proof.Generation != state.Generation || proof.AuthorityDigest != state.Digest {
		reason := nodeBearerReasonProof
		if proof.Generation != state.Generation {
			reason = nodeBearerReasonGeneration
		}
		if mayRefresh {
			_ = response.Body.Close()
			releaseSlot()
			if s.refreshNodeBearerSnapshot(r, state, identity.WriterURL) {
				return s.verifyNodeWriterBearerAttempt(r, token, false)
			}
		}
		return nil, unavailable(reason)
	}
	return proof.Claims, nil
}

func nodeBearerUnavailable(err error) bool {
	var failure *nodeBearerAdmissionError
	return errors.As(err, &failure) && failure.unavailable
}

// A locally provisioned shared signer may be used only against an intact,
// fully applied snapshot belonging to the node's enrolled writer. The caller
// still verifies signature, expiry, issuer, audience, resource and local policy.
func (s *Server) readerOfflineAuthReady() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.authState
	if !s.authInitialized || !state.ReadOnly || state.Pending || state.Generation == 0 ||
		s.nodeIdentity == nil || s.nodeIdentity.WriterID == "" ||
		s.nodeIdentity.WriterID != s.cfg.AuthSourceID || state.WriterID != s.nodeIdentity.WriterID {
		return false
	}
	bundle, err := s.readAuthSlot(state)
	return err == nil && authSnapshotDigest(bundle) == state.Digest
}

// Keep HTTP transport semantics separate from the stable machine-readable
// admission reason. None of these failures admits a request or asks for OAuth
// reconnection; proof or control-source conflicts must never downgrade auth.
func writeNodeBearerUnavailable(w http.ResponseWriter, err error) {
	reason, _ := nodeBearerUnavailableReasonCode(err)
	markWriterBearerFailure(w, reason)
	status, code, retry := http.StatusServiceUnavailable, "auth_admission_unavailable", false
	switch nodeBearerUnavailableReason(reason) {
	case nodeBearerReasonState:
		code, retry = "auth_snapshot_not_ready", true
	case nodeBearerReasonCapacity:
		status, code, retry = http.StatusTooManyRequests, "auth_admission_capacity", true
	case nodeBearerReasonTimeout:
		status, code, retry = http.StatusGatewayTimeout, "auth_writer_timeout", true
	case nodeBearerReasonTransport:
		status, code, retry = http.StatusBadGateway, "auth_writer_transport", true
	case nodeBearerReasonWriterStatus:
		code, retry = "auth_writer_not_ready", true
	case nodeBearerReasonProof:
		status, code = http.StatusBadGateway, "auth_proof_invalid"
	case nodeBearerReasonSource:
		status, code = http.StatusConflict, "auth_control_source_mismatch"
	case nodeBearerReasonGeneration:
		status, code, retry = http.StatusConflict, "auth_snapshot_generation_mismatch", true
	}
	if status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "1")
	}
	writeJSON(w, status, map[string]any{"error": "enrolled writer bearer admission unavailable", "code": code, "reason_code": reason, "stage": "writer_bearer_admission", "retryable": retry, "executed": false})
}

// refreshNodeBearerSnapshot runs only after a response from the pinned writer
// has matched the original token and control source. A version/digest conflict
// is resolved by the existing authenticated snapshot apply, never by trusting
// the conflicting proof. No operation has been dispatched at this point.
func (s *Server) refreshNodeBearerSnapshot(r *http.Request, before authSnapshotState, writer string) bool {
	guard, guarded := r.Context().Value(authAdmissionReleaseKey{}).(*authAdmissionGuard)
	if !guarded || guard == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	// Applying a snapshot needs the exclusive gate. Other callers join the
	// same refresh without retaining their reader gate or admission slot.
	releaseAuthAdmission(r)
	s.memberAuthRefreshMu.Lock()
	done := s.memberAuthRefreshDone
	leader := done == nil
	if leader {
		done = make(chan struct{})
		s.memberAuthRefreshDone = done
	}
	s.memberAuthRefreshMu.Unlock()
	if leader {
		func() {
			defer func() {
				s.memberAuthRefreshMu.Lock()
				close(done)
				s.memberAuthRefreshDone = nil
				s.memberAuthRefreshMu.Unlock()
			}()
			s.mu.Lock()
			current := s.authState
			s.mu.Unlock()
			if current.WriterID == before.WriterID && current.Generation == before.Generation && current.Digest == before.Digest {
				client := newNodeBearerAdmissionClient(s.cfg.NodeWriterConnectTo)
				defer client.CloseIdleConnections()
				s.membershipApplyControlSnapshotContext(ctx, client, writer)
			}
		}()
	} else {
		select {
		case <-done:
		case <-ctx.Done():
			return false
		}
	}
	if ctx.Err() != nil {
		return false
	}
	next, err := s.acquireAuthSnapshotAdmission(r, guard)
	if err != nil {
		return false
	}
	// The outer gate's final defer follows this replacement, and subsequent
	// claims/profile checks stay protected by the newly acquired generation.
	*r = *next
	s.mu.Lock()
	current := s.authState
	s.mu.Unlock()
	return current.WriterID == before.WriterID && !current.Pending &&
		(current.Generation != before.Generation || current.Digest != before.Digest)
}

// staleAdmissionConnection recognises the failure of a pooled connection that
// the peer closed while it was idle: no response was read, so a retry is safe.
func staleAdmissionConnection(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		strings.Contains(err.Error(), "server closed idle connection")
}
