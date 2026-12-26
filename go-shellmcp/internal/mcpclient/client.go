package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/nodebudget"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/output"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

const (
	protocolVersion       = "2025-03-26"
	modernProtocolVersion = "2026-07-28"
)

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	ID      json.RawMessage `json:"id"`
	Result  map[string]any  `json:"result"`
	Error   *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

type Client struct {
	HTTP                  *http.Client
	mu                    sync.Mutex
	stdio                 map[string]*stdioClient
	starting              map[string]*startingSession
	generations           map[string]uint64
	remote                map[string]remoteSession
	remoteClosing         map[string]bool
	validator             func(supervisor.Agent) bool
	scoped                map[string]*scopedPartition
	scopedHTTPAdmission   chan struct{}
	scopedStreamAdmission chan struct{}
	scopedEpoch           uint64
	closedScopes          map[string]closedScopeRecord
	scopedBlockedUntil    time.Time
	frozenEnv             []string
	frozenHeaders         bool
	oauthResolver         OAuthResolver
	protectedHeaders      func(supervisor.Agent) (map[string]string, error)
	protectedEnvironment  func(supervisor.Agent) (map[string]string, error)
	responseLimit         int64
}

// SetResponseLimit configures streamable HTTP child response bytes before sessions start.
func (c *Client) SetResponseLimit(limit int64) { c.mu.Lock(); c.responseLimit = limit; c.mu.Unlock() }

// OAuthResolver supplies a short-lived access token for one configured child.
// It is called immediately before each remote request, so refresh and
// auth_required remain on the child owner rather than in a proxy process.
type OAuthResolver func(context.Context, supervisor.Agent) (string, error)

type startingSession struct {
	cancel     context.CancelFunc
	done       chan struct{}
	generation uint64
}

// RuntimeStatus describes the protocol session owned by Client.
type RuntimeStatus struct {
	Ref       string    `json:"ref"`
	Running   bool      `json:"running"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at,omitempty"`
	ExitedAt  time.Time `json:"exited_at,omitempty"`
	ExitCode  int       `json:"exit_code"`
}

type stdioClient struct {
	grouped              bool
	terminateOnce        sync.Once
	terminationMu        sync.Mutex
	mu                   sync.Mutex
	stateMu              sync.Mutex
	cmd                  *exec.Cmd
	stdin                io.WriteCloser
	enc                  *json.Encoder
	dec                  *json.Decoder
	responseReader       *io.LimitedReader
	responseLimit        int64
	stderr               boundedBuffer
	nextID               int64
	staleID              any // late reply to an abandoned probe; skipped once
	startedAt            time.Time
	exitedAt             time.Time
	exitCode             int
	initializeResult     map[string]any
	modern               bool
	protectedEnvironment bool
	protectedValues      []string
	done                 chan struct{}
}

func New() *Client {
	return &Client{
		HTTP:        &http.Client{Timeout: 30 * time.Second},
		stdio:       make(map[string]*stdioClient),
		starting:    make(map[string]*startingSession),
		generations: make(map[string]uint64),
		remote:      make(map[string]remoteSession),
	}
}

// SetAgentValidator checks the registry on dispatch and process publication.
func (c *Client) SetAgentValidator(validator func(supervisor.Agent) bool) {
	c.mu.Lock()
	c.validator = validator
	c.mu.Unlock()
}

// SetOAuthResolver installs the owner-side token provider for OAuth-enabled
// remote children. Existing static headers remain unchanged for all others.
func (c *Client) SetOAuthResolver(resolver OAuthResolver) {
	c.mu.Lock()
	c.oauthResolver = resolver
	c.mu.Unlock()
}

func (c *Client) SetProtectedHeaders(resolver func(supervisor.Agent) (map[string]string, error)) {
	c.mu.Lock()
	c.protectedHeaders = resolver
	c.mu.Unlock()
}

func (c *Client) OAuthResolver() OAuthResolver {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.oauthResolver
}

// Generation is the lifecycle epoch of the original configured child ref.
// Scope-only closes do not advance it or invalidate other consumers.
func (c *Client) Generation(ref string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generations[ref]
}

// Start initializes the configured MCP server. Stdio processes and negotiated
// remote protocol sessions remain active until Close or a transport failure.
func (c *Client) Start(ctx context.Context, agent supervisor.Agent) error {
	if !agent.Enabled {
		return fmt.Errorf("mcp child %q is disabled", agent.Ref)
	}
	if agent.Transport == "stdio" {
		_, err := c.getStdio(ctx, agent)
		return err
	}
	_, err := c.ListTools(ctx, agent)
	return err
}

// Restart replaces the active stdio protocol session and initializes its
// replacement before returning.
func (c *Client) Restart(ctx context.Context, agent supervisor.Agent) error {
	if agent.Transport != "stdio" {
		return fmt.Errorf("mcp child %q restart only applies to stdio transport", agent.Ref)
	}
	if err := c.Close(agent.Ref); err != nil {
		return err
	}
	forgetLegacyChild(agent)
	return c.Start(ctx, agent)
}

// Status returns the actual stdio protocol session state. Remote transports
// do not retain a child process between calls and therefore report stopped.
func (c *Client) Status(ref string) RuntimeStatus {
	c.mu.Lock()
	session := c.stdio[ref]
	c.mu.Unlock()
	if session == nil {
		return RuntimeStatus{Ref: ref}
	}
	return session.status(ref)
}

func (c *Client) Close(ref string) error {
	scopedErr := c.closePartitions(ref, "")
	c.mu.Lock()
	c.generations[ref]++
	session := c.stdio[ref]
	starting := c.starting[ref]
	remote := c.remote[ref]
	if remote != nil {
		if c.remoteClosing == nil {
			c.remoteClosing = make(map[string]bool)
		}
		c.remoteClosing[ref] = true
	}
	c.mu.Unlock()
	if starting != nil {
		starting.cancel()
		<-starting.done
	}
	if session != nil {
		if err := session.close(); err != nil {
			return errors.Join(scopedErr, err)
		}
		c.mu.Lock()
		if c.stdio[ref] == session {
			delete(c.stdio, ref)
		}
		c.mu.Unlock()
	}
	if remote != nil {
		err := remote.close()
		c.mu.Lock()
		if c.remote[ref] == remote {
			if err == nil {
				delete(c.remote, ref)
			}
			delete(c.remoteClosing, ref)
		}
		c.mu.Unlock()
		return errors.Join(scopedErr, err)
	}
	return scopedErr
}

func (s *stdioClient) close() error {
	_ = s.stdin.Close()
	s.terminate()
	<-s.done
	return confirmStdioProcessDisposition(s.cmd, s.grouped)
}

func (s *stdioClient) status(ref string) RuntimeStatus {
	status := RuntimeStatus{Ref: ref, StartedAt: s.startedAt}
	select {
	case <-s.done:
		s.stateMu.Lock()
		status.ExitedAt = s.exitedAt
		status.ExitCode = s.exitCode
		s.stateMu.Unlock()
	default:
		status.Running = true
		if s.cmd.Process != nil {
			status.PID = s.cmd.Process.Pid
		}
	}
	return status
}

func (c *Client) CloseAll() {
	c.closePartitions("", "")
	c.mu.Lock()
	// Retired sessions can still have queued callers holding their old generation.
	for ref := range c.generations {
		c.generations[ref]++
	}
	sessions := make([]*stdioClient, 0, len(c.stdio))
	for _, session := range c.stdio {
		sessions = append(sessions, session)
	}
	remotes := make([]remoteSession, 0, len(c.remote))
	for _, session := range c.remote {
		remotes = append(remotes, session)
	}
	starting := make([]*startingSession, 0, len(c.starting))
	for _, session := range c.starting {
		starting = append(starting, session)
	}
	c.stdio = make(map[string]*stdioClient)
	c.remote = make(map[string]remoteSession)
	c.mu.Unlock()
	for _, session := range starting {
		session.cancel()
	}
	for _, session := range starting {
		<-session.done
	}
	for _, session := range sessions {
		_ = session.close()
	}
	for _, session := range remotes {
		_ = session.close()
	}
}

func (c *Client) ListTools(ctx context.Context, agent supervisor.Agent) ([]map[string]any, error) {
	return listToolsPages(ctx, func(callCtx context.Context, params map[string]any) (map[string]any, error) {
		return c.session(callCtx, agent, "tools/list", params)
	})
}

func (c *Client) CallTool(ctx context.Context, agent supervisor.Agent, name string, arguments map[string]any) (map[string]any, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("mcp child: tool name is required")
	}
	if arguments == nil {
		arguments = map[string]any{}
	}
	return c.session(ctx, agent, "tools/call", map[string]any{"name": name, "arguments": arguments})
}

// Request forwards one JSON-RPC request through the configured child transport.
func (c *Client) Request(ctx context.Context, agent supervisor.Agent, method string, params any) (map[string]any, error) {
	if strings.TrimSpace(method) == "" {
		return nil, errors.New("mcp child: method is required")
	}
	return c.session(ctx, agent, method, params)
}

// Notify sends a JSON-RPC notification to a local stdio child without waiting.
func (c *Client) Notify(ctx context.Context, agent supervisor.Agent, method string, params any) error {
	if agent.Transport != "stdio" {
		return fmt.Errorf("mcp child %q notifications only support stdio transport", agent.Ref)
	}
	session, err := c.getStdio(ctx, agent)
	if err != nil {
		return err
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	requestParams := params
	if session.modern {
		requestParams = modernRequestParams(method, params)
	}
	return session.enc.Encode(rpcRequest{JSONRPC: "2.0", Method: method, Params: requestParams})
}

func (c *Client) definitionCurrent(agent supervisor.Agent) bool {
	c.mu.Lock()
	validate := c.validator
	c.mu.Unlock()
	return validate == nil || validate(agent)
}

func (c *Client) session(ctx context.Context, agent supervisor.Agent, method string, params any) (map[string]any, error) {
	if !agent.Enabled {
		return nil, fmt.Errorf("mcp child %q is disabled", agent.Ref)
	}
	if !c.definitionCurrent(agent) {
		return nil, errors.New("mcp child configuration changed")
	}
	switch agent.Transport {
	case "stdio":
		return c.stdioSession(ctx, agent, method, params)
	case "streamable-http", "sse":
		return c.remoteSession(ctx, agent, method, params)
	default:
		return nil, fmt.Errorf("mcp child %q has unsupported transport %q", agent.Ref, agent.Transport)
	}
}

func (c *Client) stdioSession(ctx context.Context, agent supervisor.Agent, method string, params any) (result map[string]any, resultErr error) {
	// A queued call may recover a failed pipe, but cannot outlive an explicit Close.
	generation := c.rememberStdioGeneration(agent.Ref)
	var session *stdioClient
	for {
		var err error
		session, err = c.getStdioForGeneration(ctx, agent, generation)
		if err != nil {
			return nil, err
		}
		session.mu.Lock()
		if err := ctx.Err(); err != nil {
			session.mu.Unlock()
			return nil, err
		}
		if c.Generation(agent.Ref) != generation {
			session.mu.Unlock()
			return nil, fmt.Errorf("mcp child %q configuration changed while waiting", agent.Ref)
		}
		// A previous request may have retired this pipe while we queued.
		select {
		case <-session.done:
			session.mu.Unlock()
			if c.frozenHeaders && agent.ConnectionMode != "stateless" {
				return nil, errors.New("mcp stateful child exited; initialize a new connection")
			}
			continue
		default:
		}
		break
	}
	defer session.mu.Unlock()
	defer func() {
		result, resultErr = redactProtectedStdioOutput(result, resultErr, session.protectedEnvironment, session.protectedValues)
	}()
	requestParams := params
	if session.modern {
		requestParams = withInteraction(ctx, method, modernRequestParams(method, params))
	}
	if lacksFeature(session.initializeResult, method) {
		return nil, &rpcApplicationError{fmt.Errorf("mcp child %q does not offer %s", agent.Ref, method), codeMethodMissing}
	}
	parts := progressFor(ctx, method)
	requestParams = parts.request(requestParams)
	session.nextID++
	id := session.nextID
	if method == "initialize" && session.initializeResult != nil {
		return cloneMap(session.initializeResult), nil
	}
	finish := watchStdioCancellation(ctx, session.terminate)
	if err := session.enc.Encode(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: requestParams}); err != nil {
		contextErr := ctx.Err()
		finish()
		c.closeIfCurrent(agent.Ref, session)
		return nil, stdioTransportError(err, contextErr)
	}
	res, err := session.readReply(id, func(method string, params json.RawMessage) bool {
		return parts.notified(method, params, func(value map[string]any) map[string]any {
			value, _ = redactProtectedStdioOutput(value, nil, session.protectedEnvironment, session.protectedValues)
			return value
		})
	})
	finish()
	if err != nil {
		contextErr := ctx.Err()
		c.closeIfCurrent(agent.Ref, session)
		return nil, stdioTransportError(fmt.Errorf("mcp child %q decode: %w (%s)", agent.Ref, err, strings.TrimSpace(session.stderr.String())), contextErr)
	}
	if res.Error != nil {
		return nil, &rpcApplicationError{fmt.Errorf("mcp child %q RPC %d: %s", agent.Ref, res.Error.Code, res.Error.Message), res.Error.Code}
	}
	return res.Result, nil
}

func (c *Client) closeIfCurrent(ref string, session *stdioClient) {
	if err := session.close(); err != nil {
		return
	}
	c.mu.Lock()
	if c.stdio[ref] == session {
		delete(c.stdio, ref)
	}
	c.mu.Unlock()
}

// Remember admitted refs even after their pipe is retired, so CloseAll also
// invalidates requests still queued on a session removed from the active map.
func (c *Client) rememberStdioGeneration(ref string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	generation := c.generations[ref]
	c.generations[ref] = generation
	return generation
}

func (c *Client) getStdio(ctx context.Context, agent supervisor.Agent) (*stdioClient, error) {
	return c.getStdioForGeneration(ctx, agent, c.rememberStdioGeneration(agent.Ref))
}

func (c *Client) getStdioForGeneration(ctx context.Context, agent supervisor.Agent, generation uint64) (*stdioClient, error) {
	c.mu.Lock()
	if c.generations[agent.Ref] != generation {
		c.mu.Unlock()
		return nil, fmt.Errorf("mcp child %q configuration changed while waiting", agent.Ref)
	}
	if existing := c.stdio[agent.Ref]; existing != nil {
		if existing.status(agent.Ref).Running {
			c.mu.Unlock()
			return existing, nil
		}
		if c.frozenHeaders && agent.ConnectionMode != "stateless" {
			c.mu.Unlock()
			return nil, errors.New("mcp stateful child exited; initialize a new connection")
		}
		if c.frozenHeaders {
			// Even stateless protocol recovery cannot discard an unconfirmed owned
			// process group. The exited session remains reserved for explicit cleanup.
			if err := existing.close(); err != nil {
				c.mu.Unlock()
				return nil, err
			}
		}
		delete(c.stdio, agent.Ref)
	}
	if starting := c.starting[agent.Ref]; starting != nil {
		done := starting.done
		waitingGeneration := starting.generation
		c.mu.Unlock()
		select {
		case <-done:
			c.mu.Lock()
			invalidated := c.generations[agent.Ref] != waitingGeneration
			c.mu.Unlock()
			if invalidated {
				return nil, fmt.Errorf("mcp child %q configuration changed while waiting", agent.Ref)
			}
			return c.getStdioForGeneration(ctx, agent, generation)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	startCtx, cancel := context.WithCancel(ctx)
	starting := &startingSession{cancel: cancel, done: make(chan struct{}), generation: generation}
	c.starting[agent.Ref] = starting
	responseLimit := c.responseLimit
	c.mu.Unlock()

	protectedValues, err := c.resolveProtectedStdioEnvironment(agent)
	var session *stdioClient
	if err == nil && agent.EnvCredential != "" {
		c.mu.Lock()
		currentGeneration, beforeStartValidator := c.generations[agent.Ref], c.validator
		c.mu.Unlock()
		if currentGeneration != generation || beforeStartValidator != nil && !beforeStartValidator(agent) {
			err = errors.New("mcp child configuration changed before starting")
		}
	}
	if err == nil {
		session, err = startStdioResolvedEnvironmentWithLimit(startCtx, agent, c.frozenEnv, protectedValues, responseLimit)
	}
	valid := err == nil
	c.mu.Lock()
	validator := c.validator
	c.mu.Unlock()
	if valid && validator != nil {
		valid = validator(agent)
	}

	c.mu.Lock()
	publish := valid && c.generations[agent.Ref] == generation
	if publish {
		c.stdio[agent.Ref] = session
	} else if err == nil {
		err = fmt.Errorf("mcp child %q configuration changed while starting", agent.Ref)
	}
	c.mu.Unlock()
	cancel()
	if err != nil && session != nil {
		if cleanupErr := session.close(); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
			// Retain failed initialization trees for explicit disposition retry.
			c.mu.Lock()
			if c.stdio[agent.Ref] == nil {
				c.stdio[agent.Ref] = session
			}
			c.mu.Unlock()
		}
	}
	c.mu.Lock()
	if current := c.starting[agent.Ref]; current == starting {
		delete(c.starting, agent.Ref)
	}
	close(starting.done)
	c.mu.Unlock()
	if err != nil {
		return nil, protectedStdioError(err, agent.EnvCredential != "")
	}
	return session, nil
}

// stdioTransportError preserves the caller's cancellation cause when closing
// the pipe to stop an I/O operation. A completed operation remains successful.
func stdioTransportError(transportErr, contextErr error) error {
	if transportErr != nil && contextErr != nil {
		return contextErr
	}
	return transportErr
}

// Disarm cancellation before publishing or reusing the pipe. If cancellation
// already won, wait for termination before releasing the session lock.
func watchStdioCancellation(ctx context.Context, terminate func()) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		terminate()
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func startStdio(ctx context.Context, agent supervisor.Agent) (*stdioClient, error) {
	return startStdioEnvironment(ctx, agent, nil)
}

func startStdioEnvironment(ctx context.Context, agent supervisor.Agent, frozenEnv []string) (*stdioClient, error) {
	return startStdioResolvedEnvironment(ctx, agent, frozenEnv, nil)
}

func startStdioResolvedEnvironment(ctx context.Context, agent supervisor.Agent, frozenEnv []string, protectedValues map[string]string) (session *stdioClient, err error) {
	return startStdioResolvedEnvironmentWithLimit(ctx, agent, frozenEnv, protectedValues, output.DefaultChildResponseBytes)
}
func startStdioResolvedEnvironmentWithLimit(ctx context.Context, agent supervisor.Agent, frozenEnv []string, protectedValues map[string]string, limit int64) (*stdioClient, error) {
	wire := childWireFor(agent)
	session, err := startStdioProcess(ctx, agent, frozenEnv, protectedValues, limit, wire)
	if wire != wireAuto || !errors.Is(err, errProbeEndedChild) || ctx.Err() != nil {
		return session, err
	}
	// Some older servers exit on any first message but initialize.
	if err := session.close(); err != nil {
		return session, err
	}
	session, err = startStdioProcess(ctx, agent, frozenEnv, protectedValues, limit, wireLegacy)
	if err == nil {
		rememberLegacyChild(agent)
	}
	return session, err
}

func startStdioProcess(ctx context.Context, agent supervisor.Agent, frozenEnv []string, protectedValues map[string]string, limit int64, wire childWire) (session *stdioClient, err error) {
	if limit <= 0 {
		limit = output.DefaultChildResponseBytes
	}
	protectedValues, err = validatedProtectedStdioEnvironment(agent, protectedValues)
	if err != nil {
		return nil, err
	}
	defer func() { err = protectedStdioError(err, agent.EnvCredential != "") }()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	cmd := exec.Command(agent.Command, agent.Args...)
	cmd.Dir = agent.Cwd
	grouped := frozenEnv != nil
	if grouped {
		cmd.WaitDelay = 2 * time.Second
	}
	if err := prepareStdioProcess(cmd, grouped); err != nil {
		return nil, err
	}
	cmd.Env = frozenEnv
	if frozenEnv == nil {
		cmd.Env = supervisor.InheritedEnvironment(os.Environ())
		if agent.EnvCredential != "" {
			cmd.Env = protectedStdioParentEnvironment(cmd.Env)
		}
		for k, v := range agent.Env {
			cmd.Env = append(cmd.Env, k+"="+os.ExpandEnv(v))
		}
	}
	cmd.Env = mergeProtectedStdioEnvironment(cmd.Env, protectedValues)
	// A registered MCP's configured OS user is an authority boundary.
	// Never silently run a child as the ShellMCP parent's (possibly root) UID.
	if err := applyStdioUser(cmd, agent.User); err != nil {
		return nil, fmt.Errorf("mcp child %q configured user: %w", agent.Ref, err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	reader := &io.LimitedReader{R: stdout, N: limit + 1}
	session = &stdioClient{grouped: grouped, cmd: cmd, stdin: stdin, enc: json.NewEncoder(stdin), dec: json.NewDecoder(reader), responseReader: reader, responseLimit: limit, nextID: 1, startedAt: time.Now(), done: make(chan struct{}), protectedEnvironment: agent.EnvCredential != "", protectedValues: protectedStdioSecretValues(protectedValues)}
	cmd.Stderr = &session.stderr
	if err := nodebudget.Start(cmd); err != nil {
		return nil, fmt.Errorf("mcp child %q start: %w", agent.Ref, err)
	}
	go func() {
		_ = cmd.Wait()
		session.stateMu.Lock()
		session.exitedAt = time.Now()
		if cmd.ProcessState != nil {
			session.exitCode = cmd.ProcessState.ExitCode()
		}
		session.stateMu.Unlock()
		session.terminationMu.Lock()
		close(session.done)
		session.terminationMu.Unlock()
	}()
	defer watchStdioCancellation(ctx, session.terminate)()
	if err := session.handshake(ctx, agent, wire); err != nil {
		contextErr := ctx.Err()
		session.terminate()
		<-session.done
		return session, stdioTransportError(err, contextErr)
	}
	return session, nil
}

func modernRequestParams(method string, params any) map[string]any {
	result := map[string]any{}
	if input, ok := params.(map[string]any); ok && input != nil {
		for key, value := range input {
			result[key] = value
		}
	}
	meta := map[string]any{
		"io.modelcontextprotocol/protocolVersion":    modernProtocolVersion,
		"io.modelcontextprotocol/clientCapabilities": childClientCapabilities(),
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "shellmcp-go", "version": "1"},
	}
	keepRequestMeta(method, params, meta)
	result["_meta"] = meta
	return result
}

func modernDiscoverySupports(result map[string]any) bool {
	versions, ok := result["supportedVersions"].([]any)
	if !ok {
		return false
	}
	for _, version := range versions {
		if version == modernProtocolVersion {
			return true
		}
	}
	return false
}

func cloneMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	output := make(map[string]any, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

// Notifications may precede a reply. Server requests cannot be answered by this
// one-way child adapter, so fail explicitly rather than discarding them.
func readMatchingStdioResponse(dec *json.Decoder, expectedID any) (rpcResponse, error) {
	return readMatchingStdioResponseWithLimit(dec, nil, expectedID, output.DefaultChildResponseBytes)
}
func readMatchingStdioResponseWithLimit(dec *json.Decoder, reader *io.LimitedReader, expectedID any, limit int64) (rpcResponse, error) {
	return readStdioResponse(dec, reader, limit, func(id json.RawMessage) (bool, bool) {
		return responseIDMatches(id, expectedID), false
	}, nil)
}

// readReply reads the answer to one request of this session. part takes the
// partial answers that come before it.
func (s *stdioClient) readReply(id int64, part func(string, json.RawMessage) bool) (rpcResponse, error) {
	return readStdioResponse(s.dec, s.responseReader, s.responseLimit, func(got json.RawMessage) (bool, bool) {
		if s.staleID != nil && !responseIDMatches(got, id) && responseIDMatches(got, s.staleID) {
			s.staleID = nil
			return false, true
		}
		return responseIDMatches(got, id), false
	}, part)
}

func readStdioResponse(dec *json.Decoder, reader *io.LimitedReader, limit int64, match func(json.RawMessage) (wanted, skip bool), part func(string, json.RawMessage) bool) (rpcResponse, error) {
	// A busy MCP child may send many legitimate protocol notifications before
	// its reply. Keep a finite bound for a child that never responds, while
	// allowing bursts substantially larger than the previous 64-frame limit.
	const maxFrames = 4096
	for i := 0; i < maxFrames; i++ {
		var frame rpcResponse
		if reader != nil {
			reader.N = limit + 1
		}
		before := dec.InputOffset()
		err := dec.Decode(&frame)
		if dec.InputOffset()-before > limit || (reader != nil && reader.N == 0 && err != nil) {
			return rpcResponse{}, errors.New("mcp child: response exceeds configured byte limit")
		}
		if err != nil {
			return rpcResponse{}, err
		}
		if frame.JSONRPC != "2.0" {
			return rpcResponse{}, errors.New("mcp child: invalid JSON-RPC version")
		}
		if frame.Method != "" {
			if len(frame.ID) > 0 && string(frame.ID) != "null" {
				return rpcResponse{}, errors.New("mcp child: upstream server requests are unsupported")
			}
			if part != nil && part(frame.Method, frame.Params) {
				i-- // Asked for by this call, whose own deadline bounds them.
			}
			continue
		}
		wanted, skip := match(frame.ID)
		if skip {
			continue
		}
		if !wanted {
			return rpcResponse{}, errors.New("mcp child: JSON-RPC response ID does not match request")
		}
		if frame.Result == nil && frame.Error == nil {
			return rpcResponse{}, errors.New("mcp child: JSON-RPC response has no result or error")
		}
		return frame, nil
	}
	return rpcResponse{}, errors.New("mcp child: too many notifications before response")
}

// One owner may signal the process group once, only before Wait completion.
// The completion lock prevents later duplicate cleanup from targeting a group
// whose leader PID may already have been reused.
func (s *stdioClient) terminate() {
	if !s.grouped {
		terminateStdioProcess(s.cmd, false)
		return
	}
	s.terminationMu.Lock()
	defer s.terminationMu.Unlock()
	select {
	case <-s.done:
		return
	default:
	}
	s.terminateOnce.Do(func() { terminateStdioProcess(s.cmd, s.grouped) })
}
