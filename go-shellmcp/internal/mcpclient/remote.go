package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/oauth"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/output"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

type remoteSession interface {
	call(context.Context, string, any) (map[string]any, error)
	close() error
}

type streamableSession struct {
	// mu serializes session lifecycle decisions (initialize, reset, close)
	// only. Individual JSON-RPC POSTs run concurrently: streamable HTTP
	// correlates requests by Mcp-Session-Id, and holding a lock across the
	// whole round-trip serialized every caller behind the slowest child call
	// (one long GrepMesh search made the per-host fan-out sequential).
	mu              sync.Mutex
	httpClient      *http.Client
	agent           supervisor.Agent
	sessionID       atomic.Value // string
	protocolVersion atomic.Value // string
	nextID          atomic.Int64
	initialized     atomic.Bool
	frozenHeaders   bool
	protectedValues []string
	responseLimit   int64
	oauthResolver   OAuthResolver
	generation      uint64    // guarded by mu, including across reused session IDs
	closed          bool      // prevents an admitted waiter from reopening an evicted session
	decided         childWire // answer of the probe; wireAuto until there is one
}

type streamableRequestState struct {
	generation      uint64
	sessionID       string
	protocolVersion string
	agent           supervisor.Agent // the definition with its protocol decided
}

type streamableCallError struct {
	generation uint64
	err        error
}

func (e *streamableCallError) Error() string { return e.err.Error() }
func (e *streamableCallError) Unwrap() error { return e.err }

type rpcApplicationError struct {
	err  error
	code int
}

func (e *rpcApplicationError) Error() string { return e.err.Error() }
func (e *rpcApplicationError) Unwrap() error { return e.err }

func reusableRPCError(err error) bool {
	var transport *streamableCallError
	var application *rpcApplicationError
	return !errors.As(err, &transport) && errors.As(err, &application)
}

func (s *streamableSession) sessionIDString() string {
	if v := s.sessionID.Load(); v != nil {
		if id, ok := v.(string); ok {
			return id
		}
	}
	return ""
}

func (s *streamableSession) protocolVersionString() string {
	if v := s.protocolVersion.Load(); v != nil {
		if p, ok := v.(string); ok {
			return p
		}
	}
	return ""
}

type legacySSESession struct {
	mu              sync.Mutex
	httpClient      *http.Client
	agent           supervisor.Agent
	cancel          context.CancelFunc
	body            io.ReadCloser
	scanner         *bufio.Scanner
	postURL         string
	nextID          int64
	initialized     bool
	frozenHeaders   bool
	protectedValues []string
	oauthResolver   OAuthResolver
	responseLimit   int64
}

type httpStatusError struct {
	status int
	err    error
}

// IsAuthorizationRequired reports a transport-level HTTP 401, including a
// wrapped initialization error. Do not infer it from upstream message text.
func IsAuthorizationRequired(err error) bool {
	if oauth.IsAuthRequired(err) {
		return true
	}
	var statusErr *httpStatusError
	return errors.As(err, &statusErr) && statusErr.status == http.StatusUnauthorized
}

// A tool execution may legitimately outlive the discovery/handshake timeout.
// Only an explicit caller deadline grants that budget; retain the configured
// HTTP bound otherwise. Copy the client so other calls and sessions keep their
// limits, transport, headers policy and cancellation behavior.
func executionHTTPClient(client *http.Client, ctx context.Context, method string) *http.Client {
	client = remoteHTTPClient(client)
	if method == "tools/call" {
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining > 0 {
				execution := *client
				execution.Timeout = remaining
				return &execution
			}
		}
	}
	return client
}

func (e *httpStatusError) Error() string { return e.err.Error() }
func (e *httpStatusError) Unwrap() error { return e.err }

func (c *Client) getRemoteSession(agent supervisor.Agent) (remoteSession, []string, error) {
	c.mu.Lock()
	if c.remoteClosing[agent.Ref] {
		c.mu.Unlock()
		return nil, nil, errors.New("mcp remote session is closing")
	}
	session := c.remote[agent.Ref]
	if session == nil {
		resolver := c.oauthResolver
		client, frozen := c.HTTP, c.frozenHeaders || agent.AdminAttached
		var protectedValues []string
		ordinary, resolveErr := resolvedRemoteHeaders(agent, frozen)
		if resolveErr != nil {
			c.mu.Unlock()
			return nil, nil, resolveErr
		}
		if agent.AdminAttached {
			// Preserve the attachment form's stricter no-redirect policy.
			noRedirect := *client
			noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			client = &noRedirect
		}
		if agent.HeaderCredential != "" {
			if c.protectedHeaders == nil {
				c.mu.Unlock()
				return nil, nil, errors.New("protected MCP headers are unavailable")
			}
			protected, resolveErr := c.protectedHeaders(agent)
			if resolveErr != nil {
				c.mu.Unlock()
				return nil, nil, errors.New("protected MCP headers are unavailable")
			}
			protectedValues = remoteHeaderSecrets(protected)
			// Copy the resolver's map and merge case-insensitively. Ordinary
			// headers retain upstream's explicit override precedence. Both maps
			// now contain effective values; protected values are always literal.
			headers := make(map[string]string, len(protected)+len(ordinary))
			for key, value := range protected {
				headers[http.CanonicalHeaderKey(key)] = value
			}
			for key, value := range ordinary {
				headers[http.CanonicalHeaderKey(key)] = value
			}
			agent.Headers = headers
			frozen = true
		}
		if agent.ProtocolAdapter == "agentmemory-rest-v1" {
			session = &agentMemoryRESTSession{httpClient: client, agent: agent, frozenHeaders: frozen, protectedValues: protectedValues}
		} else {
			switch agent.Transport {
			case "streamable-http":
				streamable := &streamableSession{httpClient: client, agent: agent, frozenHeaders: frozen, oauthResolver: resolver, protectedValues: protectedValues, responseLimit: c.responseLimit}
				streamable.protocolVersion.Store(remoteProtocolVersion(agent))
				session = streamable
			case "sse":
				session = &legacySSESession{httpClient: client, agent: agent, frozenHeaders: frozen, oauthResolver: resolver, protectedValues: protectedValues, responseLimit: c.responseLimit}
			default:
				c.mu.Unlock()
				return nil, nil, fmt.Errorf("mcp child %q has unsupported remote transport %q", agent.Ref, agent.Transport)
			}
		}
		c.remote[agent.Ref] = session
	}
	secretValues, resolveErr := remoteSessionSecretValues(session, agent, c.frozenHeaders)
	c.mu.Unlock()
	return session, secretValues, resolveErr
}

func (c *Client) remoteSession(ctx context.Context, agent supervisor.Agent, method string, params any) (result map[string]any, err error) {
	session, secretValues, resolveErr := c.getRemoteSession(agent)
	if resolveErr != nil {
		return nil, resolveErr
	}
	defer func() { result, err = redactRemoteOutput(result, err, secretValues) }()
	result, err = session.call(ctx, method, params)
	if err != nil && !reusableRPCError(err) {
		closeSession := session.close
		var failed *streamableCallError
		if streamable, ok := session.(*streamableSession); ok && errors.As(err, &failed) {
			// Keep the generation check and eviction atomic with recovery. An
			// error from an old request must not close its replacement session.
			streamable.mu.Lock()
			defer streamable.mu.Unlock()
			if streamable.generation != failed.generation {
				return result, err
			}
			closeSession = streamable.closeLocked
		}
		c.mu.Lock()
		if c.remote[agent.Ref] != session || c.remoteClosing[agent.Ref] {
			c.mu.Unlock()
			return result, err
		}
		if c.remoteClosing == nil {
			c.remoteClosing = make(map[string]bool)
		}
		c.remoteClosing[agent.Ref] = true
		c.mu.Unlock()
		cleanupErr := closeSession()
		c.mu.Lock()
		if c.remote[agent.Ref] == session {
			if cleanupErr == nil {
				delete(c.remote, agent.Ref)
			}
			delete(c.remoteClosing, agent.Ref)
		}
		c.mu.Unlock()
		err = errors.Join(err, cleanupErr)
	}
	return result, err
}

func (s *streamableSession) call(ctx context.Context, method string, params any) (map[string]any, error) {
	for attempt := 0; attempt < 2; attempt++ {
		state, err := s.ensureInitialized(ctx)
		if err != nil {
			return nil, &streamableCallError{generation: state.generation, err: err}
		}
		id := s.nextID.Add(1)
		result, _, err := s.rpc(ctx, rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}, state)
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && statusErr.status == http.StatusNotFound && state.sessionID != "" && attempt == 0 && (!s.frozenHeaders || s.agent.ConnectionMode == "stateless") {
			s.beginReinitialize(state)
			// A sibling may already have recovered; retry through its generation.
			continue
		}
		if err != nil && !reusableRPCError(err) {
			err = &streamableCallError{generation: state.generation, err: err}
		}
		return result, err
	}
	return nil, fmt.Errorf("mcp child %q session recovery failed", s.agent.Ref)
}

// ensureInitialized returns one coherent request snapshot. Only the handshake
// holds mu across network IO; ordinary round-trips use the snapshot concurrently.
func (s *streamableSession) ensureInitialized(ctx context.Context) (streamableRequestState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return s.requestStateLocked(), errors.New("mcp remote session is closed")
	}
	if !s.initialized.Load() {
		if s.wire() == wireAuto {
			modern, err := s.probeModern(ctx)
			if err != nil {
				return s.requestStateLocked(), err
			}
			if s.decided = wireLegacy; modern {
				s.decided = wireModern
			}
			s.reset()
		}
		if s.wire() == wireModern {
			s.initialized.Store(true)
			return s.requestStateLocked(), nil
		}
		if err := s.initialize(ctx); err != nil {
			// The next session decides again: the server may be starting up.
			s.decided = wireAuto
			forgetLegacyChild(s.agent)
			return s.requestStateLocked(), err
		}
	}
	return s.requestStateLocked(), nil
}

func (s *streamableSession) requestStateLocked() streamableRequestState {
	return streamableRequestState{s.generation, s.sessionIDString(), s.protocolVersionString(), s.wire().apply(s.agent)}
}

// Invalidate only the generation that actually returned 404. Concurrent callers
// reuse an in-progress or completed replacement instead of resetting it again.
func (s *streamableSession) beginReinitialize(state streamableRequestState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed && s.generation == state.generation && s.sessionIDString() == state.sessionID {
		s.reset()
	}
}

func (s *streamableSession) initialize(ctx context.Context) error {
	s.reset()
	id := s.nextID.Add(1)
	params := initializeParams()
	result, sessionID, err := s.rpc(ctx, rpcRequest{JSONRPC: "2.0", ID: id, Method: "initialize", Params: params}, s.requestStateLocked())
	if err != nil {
		return err
	}
	if negotiated, ok := result["protocolVersion"].(string); ok && strings.TrimSpace(negotiated) != "" {
		s.protocolVersion.Store(negotiated)
	}
	s.sessionID.Store(sessionID)
	if _, _, err := s.rpc(ctx, rpcRequest{JSONRPC: "2.0", Method: "notifications/initialized", Params: map[string]any{}}, s.requestStateLocked()); err != nil {
		return err
	}
	s.initialized.Store(true)
	return nil
}

func (s *streamableSession) rpc(ctx context.Context, payload rpcRequest, state streamableRequestState) (map[string]any, string, error) {
	payload.Params = remoteRequestParams(payload.Method, payload.Params, state.agent)
	payload.Params = withChildTaskCapability(ctx, state.agent, payload.Method, payload.Params)
	payload.Params = withInteraction(ctx, payload.Method, payload.Params)
	parts := progressFor(ctx, payload.Method)
	payload.Params = parts.request(payload.Params)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, state.sessionID, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.agent.URL, bytes.NewReader(body))
	if err != nil {
		return nil, state.sessionID, err
	}
	if err := setRemoteHeadersForRequest(ctx, req, state.agent, state.protocolVersion, s.frozenHeaders, s.oauthResolver); err != nil {
		return nil, state.sessionID, err
	}
	setModernRemoteHeaders(req, payload.Method, payload.Params, state.agent)
	if state.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", state.sessionID)
	}
	resp, err := executionHTTPClient(s.httpClient, ctx, payload.Method).Do(req)
	if err != nil {
		return nil, state.sessionID, fmt.Errorf("mcp child %q HTTP: %w", s.agent.Ref, err)
	}
	defer resp.Body.Close()
	sessionID := state.sessionID
	if header := resp.Header.Get("Mcp-Session-Id"); header != "" {
		sessionID = header
		// Only initialize publishes the returned ID. A late ordinary response
		// cannot overwrite the current generation with its old session header.
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if s.agent.HeaderCredential != "" {
			return nil, sessionID, &httpStatusError{status: resp.StatusCode, err: fmt.Errorf("mcp child %q HTTP %d", s.agent.Ref, resp.StatusCode)}
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		// A modern server puts its own JSON-RPC error into the 4xx body.
		var refusal rpcResponse
		if state.agent.ProtocolVersion == modernProtocolVersion && resp.StatusCode != http.StatusUnauthorized && json.Unmarshal(data, &refusal) == nil &&
			responseIDMatches(refusal.ID, payload.ID) && refusal.Error != nil && validateRemoteRPCResponse(data, refusal) == nil {
			_, err := responseResult(s.agent.Ref, refusal)
			return nil, sessionID, &rpcApplicationError{err, refusal.Error.Code}
		}
		err := fmt.Errorf("mcp child %q HTTP %d: %s", s.agent.Ref, resp.StatusCode, strings.TrimSpace(string(data)))
		return nil, sessionID, &httpStatusError{status: resp.StatusCode, err: err}
	}
	if payload.ID == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return map[string]any{}, sessionID, nil
	}
	limit := s.responseLimit
	if limit <= 0 {
		limit = output.DefaultChildResponseBytes
	}
	decoded, err := readRPCResponse(resp, payload.ID, limit, func(method string, params json.RawMessage) bool {
		return parts.notified(method, params, s.hidden)
	})
	if err != nil {
		return nil, sessionID, fmt.Errorf("mcp child %q decode: %w", s.agent.Ref, err)
	}
	result, err := responseResult(s.agent.Ref, decoded)
	if decoded.Error != nil && err != nil {
		err = &rpcApplicationError{err, decoded.Error.Code}
	}
	return result, sessionID, err
}

// hidden removes the values that redactRemoteOutput removes from the answer.
func (s *streamableSession) hidden(value map[string]any) map[string]any {
	secrets, err := remoteSessionSecretValues(s, s.agent, s.frozenHeaders)
	if err != nil {
		return nil
	}
	value, _ = redactRemoteOutput(value, nil, secrets)
	return value
}

func (s *streamableSession) reset() {
	s.generation++
	s.sessionID.Store("")
	s.protocolVersion.Store(remoteProtocolVersion(s.wire().apply(s.agent)))
	s.initialized.Store(false)
}

func (s *streamableSession) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeLocked()
}

func (s *streamableSession) closeLocked() (err error) {
	headers, resolveErr := resolvedRemoteHeaders(s.agent, s.frozenHeaders)
	if resolveErr != nil {
		return resolveErr
	}
	defer func() {
		_, err = redactRemoteOutput(nil, err, append(remoteHeaderSecrets(headers), s.protectedValues...))
	}()
	s.closed = true
	if s.sessionIDString() == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.agent.URL, nil)
	if err != nil {
		return err
	}
	if err := setRemoteHeadersForRequest(ctx, req, s.agent, s.protocolVersionString(), s.frozenHeaders, s.oauthResolver); err != nil {
		if oauth.IsAuthRequired(err) {
			s.reset()
			return nil
		}
		return err
	}
	req.Header.Set("Mcp-Session-Id", s.sessionIDString())
	resp, err := remoteHTTPClient(s.httpClient).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode == http.StatusMethodNotAllowed && !s.frozenHeaders) {
		s.reset()
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("mcp child %q DELETE HTTP %d", s.agent.Ref, resp.StatusCode)
	}
	s.reset()
	return nil
}

func (s *legacySSESession) call(ctx context.Context, method string, params any) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.initialized {
		if err := s.open(ctx); err != nil {
			return nil, err
		}
		s.nextID++
		result, err := s.rpc(ctx, rpcRequest{JSONRPC: "2.0", ID: s.nextID, Method: "initialize", Params: initializeParams()})
		if err != nil {
			return nil, err
		}
		_ = result
		if _, err := s.rpc(ctx, rpcRequest{JSONRPC: "2.0", Method: "notifications/initialized", Params: map[string]any{}}); err != nil {
			return nil, err
		}
		s.initialized = true
	}
	s.nextID++
	return s.rpc(ctx, rpcRequest{JSONRPC: "2.0", ID: s.nextID, Method: method, Params: params})
}

func (s *legacySSESession) open(ctx context.Context) error {
	streamCtx, cancel := context.WithCancel(context.Background())
	handshakeCtx, cancelHandshake := context.WithTimeout(ctx, sseHandshakeTimeout(s.httpClient.Timeout))
	defer cancelHandshake()
	stopCancellation := context.AfterFunc(handshakeCtx, cancel)
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, s.agent.URL, nil)
	if err != nil {
		stopCancellation()
		cancel()
		return err
	}
	if err := setRemoteHeadersForRequest(ctx, req, s.agent, protocolVersion, s.frozenHeaders, s.oauthResolver); err != nil {
		stopCancellation()
		cancel()
		return err
	}
	streamClient := *remoteHTTPClient(s.httpClient)
	streamClient.Timeout = 0
	resp, err := streamClient.Do(req)
	if err != nil {
		stopCancellation()
		cancel()
		if handshakeCtx.Err() != nil {
			return handshakeCtx.Err()
		}
		return fmt.Errorf("mcp child %q SSE GET: %w", s.agent.Ref, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		stopCancellation()
		cancel()
		return &httpStatusError{status: resp.StatusCode, err: fmt.Errorf("mcp child %q SSE GET HTTP %d", s.agent.Ref, resp.StatusCode)}
	}
	limit := s.responseLimit
	if limit <= 0 {
		limit = output.DefaultChildResponseBytes
	}
	scanner := newSSEScannerWithLimit(resp.Body, limit)
	endpoint, err := readSSEDataWithLimit(scanner, limit)
	if err != nil {
		stopCancellation()
		resp.Body.Close()
		cancel()
		if handshakeCtx.Err() != nil {
			return handshakeCtx.Err()
		}
		return fmt.Errorf("mcp child %q SSE endpoint: %w", s.agent.Ref, err)
	}
	if !stopCancellation() && handshakeCtx.Err() != nil {
		resp.Body.Close()
		cancel()
		return handshakeCtx.Err()
	}
	base, err := url.Parse(s.agent.URL)
	if err != nil {
		resp.Body.Close()
		cancel()
		return err
	}
	relative, err := url.Parse(string(endpoint))
	if err != nil {
		resp.Body.Close()
		cancel()
		return err
	}
	endpointURL := base.ResolveReference(relative)
	if !sameRemoteOrigin(base, endpointURL) {
		resp.Body.Close()
		cancel()
		return errors.New("remote MCP SSE endpoint must remain on its configured origin")
	}
	s.cancel = cancel
	s.body = resp.Body
	s.scanner = scanner
	s.postURL = endpointURL.String()
	_ = ctx
	return nil
}

func (s *legacySSESession) rpc(ctx context.Context, payload rpcRequest) (map[string]any, error) {
	// Interrupt scanner reads during initialize as well as ordinary calls.
	streamCancel := s.cancel
	stop := context.AfterFunc(ctx, func() {
		if streamCancel != nil {
			streamCancel()
		}
	})
	defer stop()
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.postURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if err := setRemoteHeadersForRequest(ctx, req, s.agent, protocolVersion, s.frozenHeaders, s.oauthResolver); err != nil {
		return nil, err
	}
	resp, err := executionHTTPClient(s.httpClient, ctx, payload.Method).Do(req)
	if err != nil {
		return nil, fmt.Errorf("mcp child %q SSE POST: %w", s.agent.Ref, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &httpStatusError{status: resp.StatusCode, err: fmt.Errorf("mcp child %q SSE POST HTTP %d", s.agent.Ref, resp.StatusCode)}
	}
	if payload.ID == nil {
		return map[string]any{}, nil
	}
	for {
		limit := s.responseLimit
		if limit <= 0 {
			limit = output.DefaultChildResponseBytes
		}
		data, err := readSSEDataWithLimit(s.scanner, limit)
		if err != nil {
			// The independent stream is canceled when the caller finishes.
			// Preserve its actual deadline/cancellation classification.
			if contextErr := ctx.Err(); contextErr != nil {
				return nil, contextErr
			}
			return nil, err
		}
		var decoded rpcResponse
		if err := json.Unmarshal(data, &decoded); err != nil {
			return nil, err
		}
		if responseIDMatches(decoded.ID, payload.ID) {
			return responseResult(s.agent.Ref, decoded)
		}
	}
}

func (s *legacySSESession) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	if s.body != nil {
		return s.body.Close()
	}
	return nil
}

func initializeParams() map[string]any {
	return map[string]any{"protocolVersion": protocolVersion, "capabilities": childClientCapabilities(), "clientInfo": map[string]any{"name": "shellmcp-go", "version": "1"}}
}

func remoteProtocolVersion(agent supervisor.Agent) string {
	if agent.ProtocolVersion == modernProtocolVersion {
		return modernProtocolVersion
	}
	return protocolVersion
}

func modernRequestMetadata() map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    modernProtocolVersion,
		"io.modelcontextprotocol/clientCapabilities": childClientCapabilities(),
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "shellmcp-go", "version": "1"},
	}
}

func remoteRequestParams(method string, params any, agent supervisor.Agent) any {
	if agent.ProtocolVersion != modernProtocolVersion {
		if input, ok := params.(map[string]any); ok {
			if meta, ok := input["_meta"].(map[string]any); ok && meta["io.modelcontextprotocol/protocolVersion"] == modernProtocolVersion {
				copyParams := make(map[string]any, len(input))
				for k, v := range input {
					copyParams[k] = v
				}
				copyMeta := make(map[string]any, len(meta))
				for k, v := range meta {
					if k != "io.modelcontextprotocol/protocolVersion" {
						copyMeta[k] = v
					}
				}
				copyParams["_meta"] = copyMeta
				return copyParams
			}
		}
		return params
	}
	result := map[string]any{}
	if input, ok := params.(map[string]any); ok && input != nil {
		for key, value := range input {
			result[key] = value
		}
	}
	meta := modernRequestMetadata()
	if incoming, ok := result["_meta"].(map[string]any); ok {
		if info, ok := incoming["io.modelcontextprotocol/clientInfo"].(map[string]any); ok {
			if name, ok := info["name"].(string); ok {
				if version, ok := info["version"].(string); ok {
					meta["io.modelcontextprotocol/clientInfo"] = map[string]any{"name": name, "version": version}
				}
			}
		}
		if caps, ok := incoming["io.modelcontextprotocol/clientCapabilities"].(map[string]any); ok {
			extensions, _ := caps["extensions"].(map[string]any)
			ui, present := extensions["io.modelcontextprotocol/ui"].(map[string]any)
			filtered := map[string]any{}
			if present {
				app := map[string]any{}
				if mime, ok := ui["mimeTypes"].([]any); ok {
					values := make([]any, 0, len(mime))
					for _, v := range mime {
						if text, ok := v.(string); ok {
							values = append(values, text)
						}
					}
					app["mimeTypes"] = values
				}
				filtered["io.modelcontextprotocol/ui"] = app
			}
			meta["io.modelcontextprotocol/clientCapabilities"] = map[string]any{"extensions": filtered}
		}
	}
	keepRequestMeta(method, params, meta)
	result["_meta"] = meta
	return result
}

func setModernRemoteHeaders(req *http.Request, method string, params any, agent supervisor.Agent) {
	if agent.ProtocolVersion != modernProtocolVersion {
		return
	}
	req.Header.Set("MCP-Protocol-Version", modernProtocolVersion)
	req.Header.Set("Mcp-Method", method)
	field := ""
	switch method {
	case "tools/call", "prompts/get":
		field = "name"
	case "resources/read":
		field = "uri"
	case "tasks/get", "tasks/update", "tasks/cancel":
		field = "taskId"
	}
	if field == "" {
		return
	}
	input, _ := params.(map[string]any)
	name, _ := input[field].(string)
	encode := strings.Trim(name, " \t") != name || (strings.HasPrefix(name, "=?base64?") && strings.HasSuffix(name, "?="))
	for i := 0; i < len(name); i++ {
		if (name[i] < 0x20 && name[i] != '\t') || name[i] > 0x7e {
			encode = true
			break
		}
	}
	if encode {
		name = "=?base64?" + base64.StdEncoding.EncodeToString([]byte(name)) + "?="
	}
	req.Header.Set("Mcp-Name", name)
}

func setRemoteHeaders(req *http.Request, agent supervisor.Agent, version string) {
	setRemoteHeadersResolved(req, agent, version, false)
}

func setRemoteHeadersResolved(req *http.Request, agent supervisor.Agent, version string, frozen bool) error {
	headers, err := resolvedRemoteHeaders(agent, frozen)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", version)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return nil
}

func setRemoteHeadersForRequest(ctx context.Context, req *http.Request, agent supervisor.Agent, version string, frozen bool, resolver OAuthResolver) error {
	if err := setRemoteHeadersResolved(req, agent, version, frozen); err != nil {
		return err
	}
	if agent.OAuth == nil || !agent.OAuth.Enabled {
		return nil
	}
	if resolver == nil {
		return &oauth.AuthRequiredError{Ref: agent.Ref}
	}
	token, err := resolver(ctx, agent)
	if err != nil {
		return err
	}
	if strings.TrimSpace(token) == "" {
		return &oauth.AuthRequiredError{Ref: agent.Ref}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

func readMatchingRPCResponse(resp *http.Response, expectedID any) (rpcResponse, error) {
	return readMatchingRPCResponseWithLimit(resp, expectedID, output.DefaultChildResponseBytes)
}
func readMatchingRPCResponseWithLimit(resp *http.Response, expectedID any, limit int64) (rpcResponse, error) {
	return readRPCResponse(resp, expectedID, limit, nil)
}
func readRPCResponse(resp *http.Response, expectedID any, limit int64, part func(string, json.RawMessage) bool) (rpcResponse, error) {
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return rpcResponse{}, err
		}
		if int64(len(data)) > limit {
			return rpcResponse{}, errors.New("mcp child: response exceeds configured byte limit")
		}
		var decoded rpcResponse
		if err := json.Unmarshal(data, &decoded); err != nil {
			return rpcResponse{}, err
		}
		if !responseIDMatches(decoded.ID, expectedID) {
			return rpcResponse{}, errors.New("JSON-RPC response ID does not match request")
		}
		if err := validateRemoteRPCResponse(data, decoded); err != nil {
			return rpcResponse{}, err
		}
		return decoded, nil
	}
	budget := newFrameBudget(resp.Body, limit)
	scanner := newSSEScannerWithLimit(budget, limit)
	for {
		data, err := readSSEDataWithLimit(scanner, limit)
		if err != nil {
			return rpcResponse{}, err
		}
		var decoded rpcResponse
		if err := json.Unmarshal(data, &decoded); err != nil {
			return rpcResponse{}, err
		}
		if responseIDMatches(decoded.ID, expectedID) {
			if err := validateRemoteRPCResponse(data, decoded); err != nil {
				return rpcResponse{}, err
			}
			return decoded, nil
		}
		if part != nil && len(decoded.ID) == 0 && part(decoded.Method, decoded.Params) {
			budget.renew()
			continue
		}
		if len(decoded.ID) != 0 {
			return rpcResponse{}, errors.New("JSON-RPC response ID does not match request")
		}
	}
}

func validateRemoteRPCResponse(data []byte, decoded rpcResponse) error {
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if decoded.JSONRPC != "2.0" || json.Unmarshal(data, &envelope) != nil ||
		(len(envelope.Error) == 0) == (len(envelope.Result) == 0) {
		return errors.New("mcp child: invalid JSON-RPC response")
	}
	if len(envelope.Error) > 0 {
		var rpcErr struct {
			Code    *int    `json:"code"`
			Message *string `json:"message"`
		}
		if json.Unmarshal(envelope.Error, &rpcErr) != nil || rpcErr.Code == nil || rpcErr.Message == nil {
			return errors.New("mcp child: invalid JSON-RPC error")
		}
	}
	return nil
}

func newSSEScanner(reader io.Reader) *bufio.Scanner {
	return newSSEScannerWithLimit(reader, output.DefaultChildResponseBytes)
}
func newSSEScannerWithLimit(reader io.Reader, limit int64) *bufio.Scanner {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, min(int64(4096), limit)), int(limit))
	return scanner
}

func readSSEData(scanner *bufio.Scanner) ([]byte, error) {
	return readSSEDataWithLimit(scanner, output.DefaultChildResponseBytes)
}
func readSSEDataWithLimit(scanner *bufio.Scanner, limit int64) ([]byte, error) {
	var lines []string
	var size int64
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(lines) > 0 {
				return []byte(strings.Join(lines, "\n")), nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			value := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			size += int64(len(value)) + 1
			if size-1 > limit {
				return nil, errors.New("mcp child: response exceeds configured byte limit")
			}
			lines = append(lines, value)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("mcp child: SSE stream ended before a data event")
}

func responseIDMatches(raw json.RawMessage, expected any) bool {
	if len(raw) == 0 {
		return false
	}
	want, err := json.Marshal(expected)
	return err == nil && bytes.Equal(bytes.TrimSpace(raw), want)
}

func responseResult(ref string, decoded rpcResponse) (map[string]any, error) {
	if decoded.Error != nil {
		err := fmt.Errorf("mcp child %q RPC %d: %s", ref, decoded.Error.Code, decoded.Error.Message)
		if decoded.Error.Code == -32021 && requiresTasksExtension(decoded.Error.Data) {
			return nil, &childTasksRequirementError{err}
		}
		return nil, err
	}
	return decoded.Result, nil
}

func sseHandshakeTimeout(configured time.Duration) time.Duration {
	if configured > 0 {
		return configured
	}
	return 30 * time.Second
}
