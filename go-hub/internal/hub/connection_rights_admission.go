package hub

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
)

var errConnectionRevoked = errors.New("OAuth connection is unavailable or revoked")

type signedAdmission int

const (
	// The local decision cannot settle this token: ask the leader as before.
	admissionUnknown signedAdmission = iota
	admissionGranted
	// Known here as revoked. The leader may still know better, but its silence
	// does not admit the token.
	admissionRevoked
)

// signConnectionJWT adds the issuer's own signature to an ordinary access
// token. It is made with a key that only a possible leader can derive and that
// every node can check.
func (s *Server) signConnectionJWT(claims map[string]any) (string, error) {
	signer, err := connectionrights.SigningKey(s.cfg.OAuthClientSecret)
	if err != nil {
		return s.signJWT(claims)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	segment := b64url(payload)
	signature, err := connectionrights.SignPayload(signer, segment)
	if err != nil {
		return "", err
	}
	return s.signJWTSegment(map[string]any{"alg": "HS256", "typ": "JWT", connectionrights.TokenHeader: signature}, segment)
}

// verifySignedConnection decides one OAuth token from what this node already
// holds. It repeats the leader's own checks against the leader's public names,
// because this node answers under another address.
func (s *Server) verifySignedConnection(token string) (map[string]any, signedAdmission) {
	s.connectionRights.mu.RLock()
	bundle, key, records := s.connectionRights.bundle, s.connectionRights.key, s.connectionRights.records
	s.connectionRights.mu.RUnlock()
	parts := strings.Split(token, ".")
	if len(parts) != 3 || key == nil {
		return nil, admissionUnknown
	}
	var header map[string]any
	rawHeader, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(rawHeader, &header) != nil {
		return nil, admissionUnknown
	}
	if mac, err := base64.RawURLEncoding.Strict().DecodeString(parts[2]); err != nil || len(mac) != 32 ||
		!connectionrights.VerifyPayload(key, parts[1], firstString(header, connectionrights.TokenHeader)) {
		return nil, admissionUnknown
	}
	var claims map[string]any
	rawClaims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(rawClaims, &claims) != nil {
		return nil, admissionUnknown
	}
	now := s.now()
	iat := int64(intFromAny(claims["iat"]))
	resource, _ := claims["resource"].(string)
	issuer, _ := claims["iss"].(string)
	scope, _ := claims["scope"].(string)
	if now.Unix() > int64(intFromAny(claims["exp"])) || iat <= 0 || iat > now.Unix()+60 || firstString(claims, "jti") != "" ||
		firstString(claims, "sub") == "" || !validJWTScopes(scope) || firstString(claims, "kid") != bundle.TokenKID ||
		!publicURLMatchesAny(issuer, bundle.Issuers) || !publicURLMatchesAny(resource, bundle.Resources) ||
		!jwtAudienceMatchesAny(claims["aud"], bundle.Resources) {
		return nil, admissionUnknown
	}
	record, known := records[claimsSubject(claims)]
	if known && connectionrights.Revoked(record) {
		return nil, admissionRevoked
	}
	if !known || connectionrights.Expired(record, now) || !s.connectionSnapshotReady(bundle.Generation) {
		return nil, admissionUnknown
	}
	if err := s.admitOAuthClient(claims); err != nil {
		if errors.Is(err, errConnectionRevoked) {
			return nil, admissionRevoked
		}
		return nil, admissionUnknown
	}
	return claims, admissionGranted
}

// connectionSnapshotReady requires an applied access snapshot of the enrolled
// leader, not older than the decisions: the profile and the client registration
// come from it.
func (s *Server) connectionSnapshotReady(decisions uint64) bool {
	applied := s.appliedAccessGeneration()
	return applied != 0 && applied >= decisions
}

// appliedAccessGeneration does not take the access gate, because a request that
// asks already holds it.
func (s *Server) appliedAccessGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authInitialized || s.authState.Pending {
		return 0
	}
	return s.authState.Generation
}

var errConnectionUnknown = errors.New("OAuth connection is not known on this node")

// admitOAuthClient checks the registration behind verified claims.
func (s *Server) admitOAuthClient(claims map[string]any) error {
	s.mu.Lock()
	stateErr := s.refreshOAuthClientsStateLocked()
	id, clientID := oauthConnectionID(claims), firstString(claims, "client_id")
	client, exists := s.oauthClients[id]
	parent, registered := s.oauthClients[clientID]
	s.mu.Unlock()
	if stateErr != nil {
		return stateErr
	}
	if !exists {
		return errConnectionUnknown
	}
	return oauthClientDecision(claims, client, true, parent, registered)
}

func oauthClientDecision(claims map[string]any, client oauthClientMetadata, exists bool, parent oauthClientMetadata, registered bool) error {
	clientID := firstString(claims, "client_id")
	fullOwner := exists && oauthHasFullOwnerShape(client)
	if (oauthConnectionID(claims) != clientID && (!registered || parent.Revoked || !exists || client.RegistrationID != clientID)) ||
		client.Revoked || (claims["oauth_onboarded"] == true && !client.Onboarded && !fullOwner) {
		return errConnectionRevoked
	}
	if fullOwner {
		delete(claims, "oauth_onboarded")
	}
	return nil
}

// ensureConnectionRights covers the seconds between a new or changed
// connection and the next maintenance pass, before its command is queued.
func (s *Server) ensureConnectionRights(r *http.Request, claims map[string]any) {
	machines := []string{"*"}
	if profile, bound := AccessProfileFromRequest(r); bound {
		machines = profileMachines(profile.AllowedTargets)
	}
	bundle, records := s.connectionRights.current()
	subject := claimsSubject(claims)
	record, known := records[subject]
	if known && !connectionrights.Expired(record, s.now()) && (connectionrights.Grants(record, machines) || !s.signsConnectionRights()) {
		return
	}
	// An identity that the access state does not list, or a profile that cannot
	// be signed, must not cost a full pass on every request.
	if s.connectionRights.recentlyTried(subject, machines, s.now()) {
		return
	}
	if s.signsConnectionRights() {
		_, err := s.refreshConnectionRights(false)
		s.connectionRights.report(err)
		return
	}
	if bundle.Revision == "" {
		return // The leader is older, or nothing was received yet.
	}
	client := newNodeMembershipClient(s.cfg.NodeWriterConnectTo)
	defer client.CloseIdleConnections()
	client.Timeout = connectionRightsInterval
	if writer, route := s.memberWriterRoute(client); writer != "" {
		s.pullConnectionRights(route, writer, false)
	}
}

// announceRevocations adds the newest revocations to a heartbeat reply. They
// never travel with a command: an executor counts everything in an offer against
// one limit, so the list would push the command itself out.
func (s *Server) announceRevocations(settings map[string]any) {
	if revoked := s.connectionRights.revocations(); len(revoked) > 0 {
		settings[connectionrights.UpdatesField] = revoked
	}
}

// idleExecutorSettingsLocked answers a poll that found no work. An executor may
// run without heartbeats, so one that checks rights learns revocations here too.
func (s *Server) idleExecutorSettingsLocked(r *http.Request) map[string]any {
	settings := s.shellRuntimeSettingsLocked()
	if r != nil && r.URL.Query().Get(connectionrights.Capability) == "1" {
		s.announceRevocations(settings)
	}
	return settings
}

// attachConnectionRights adds the caller's newest signed decision to an offer
// for an executor that asks for it. Without one the executor refuses by itself.
func (s *Server) attachConnectionRights(payload map[string]any, job *shellJob, r *http.Request) {
	if r != nil && r.URL.Query().Get(connectionrights.Capability) == "1" {
		s.addConnectionRights(payload, job)
	}
}

func (s *Server) addConnectionRights(payload map[string]any, job *shellJob) {
	if record := s.connectionRights.recordFor(connectionSubject(job.Caller)); record != nil {
		payload[connectionrights.Field] = slices.Clone(record)
	}
}
