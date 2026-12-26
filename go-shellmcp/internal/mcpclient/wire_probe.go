package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

// childWire is the protocol generation spoken with one child. An author does
// not have to declare it: the executor asks server/discover first, as the
// 2026-07-28 specification requires, and falls back to initialize.
type childWire uint8

const (
	wireAuto childWire = iota
	wireLegacy
	wireModern
)

// stdioProbeWait is how long a silent child is asked server/discover only.
// After it both handshakes wait in its pipe and whichever answer comes wins,
// so a child that starts slowly is never misread.
const stdioProbeWait = 500 * time.Millisecond

// httpProbeLimit bounds a server that accepts the probe and never answers it.
// The probe takes at most half of the caller's time: initialize needs the rest.
const httpProbeLimit = 10 * time.Second

// httpSilenceKept is how long such a server is not asked again. Nobody restarts
// a remote server here, so an updated one has to be noticed in time.
const httpSilenceKept = time.Hour

// probeID never meets the numbered requests that follow it.
const probeID = "server-discover"

var errProbeEndedChild = errors.New("child exited on server/discover")

func childWireFor(agent supervisor.Agent) childWire {
	switch {
	case agent.ProtocolVersion == modernProtocolVersion:
		return wireModern
	case agent.ProtocolVersion == "legacy" || agent.ProtocolAdapter != "":
		return wireLegacy
	case agent.Transport == "stdio" && knownLegacyChild(agent):
		return wireLegacy
	case agent.Transport == "stdio" || agent.Transport == "streamable-http":
		return wireAuto
	}
	return wireLegacy
}

// apply returns the definition as the request builders read it.
func (w childWire) apply(agent supervisor.Agent) supervisor.Agent {
	if w == wireModern {
		agent.ProtocolVersion = modernProtocolVersion
	}
	return agent
}

// legacyChildren remembers the children whose probe costs a process or a wait,
// so that their next start goes straight to initialize. It lives in memory only:
// an updated server is asked again after a restart by hand or of the node.
var legacyChildren = struct {
	sync.Mutex
	seen map[string]time.Time
}{seen: map[string]time.Time{}}

func rememberLegacyChild(agent supervisor.Agent) {
	_, _, key := effectiveDefinition(agent)
	legacyChildren.Lock()
	defer legacyChildren.Unlock()
	if len(legacyChildren.seen) >= 1024 {
		clear(legacyChildren.seen)
	}
	legacyChildren.seen[key] = time.Now()
}

func forgetLegacyChild(agent supervisor.Agent) {
	_, _, key := effectiveDefinition(agent)
	legacyChildren.Lock()
	delete(legacyChildren.seen, key)
	legacyChildren.Unlock()
}

func knownLegacyChild(agent supervisor.Agent) bool {
	legacyChildren.Lock()
	defer legacyChildren.Unlock()
	if len(legacyChildren.seen) == 0 {
		return false
	}
	_, _, key := effectiveDefinition(agent)
	since, known := legacyChildren.seen[key]
	return known && (agent.Transport == "stdio" || time.Since(since) < httpSilenceKept)
}

// isModernDiscovery is the only positive proof of a 2026-07-28 server. Any
// other answer, whatever its error code, means initialize.
func isModernDiscovery(result map[string]any) bool { return modernDiscoverySupports(result) }

type stdioReply struct {
	frame rpcResponse
	err   error
}

// handshake settles the protocol of a freshly started child.
func (s *stdioClient) handshake(ctx context.Context, agent supervisor.Agent, wire childWire) error {
	send := func(id any, method string, params any) error {
		return s.enc.Encode(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	}
	if wire == wireLegacy {
		if err := send(1, "initialize", initializeParams()); err != nil {
			return err
		}
		reply, err := s.readReply(1, nil)
		if err != nil {
			return err
		}
		return s.finishInitialize(agent, reply)
	}
	if wire == wireModern {
		if err := send(1, "server/discover", modernRequestParams("server/discover", nil)); err != nil {
			return err
		}
		reply, err := s.readReply(1, nil)
		if err != nil {
			return err
		}
		if reply.Error != nil {
			return fmt.Errorf("mcp child %q initialize: %s", agent.Ref, reply.Error.Message)
		}
		if !isModernDiscovery(reply.Result) {
			return fmt.Errorf("mcp child %q discovery did not advertise protocol %s", agent.Ref, modernProtocolVersion)
		}
		s.modern, s.initializeResult = true, cloneMap(reply.Result)
		return nil
	}

	// The probe has a name for an id, so initialize and the calls after it are
	// numbered as if it had never been sent.
	if err := send(probeID, "server/discover", modernRequestParams("server/discover", nil)); err != nil {
		return errors.Join(errProbeEndedChild, err)
	}
	replies := make(chan stdioReply, 1)
	read := func() {
		frame, err := readStdioResponse(s.dec, s.responseReader, s.responseLimit, func(id json.RawMessage) (bool, bool) {
			return responseIDMatches(id, probeID) || responseIDMatches(id, 1), false
		}, nil)
		replies <- stdioReply{frame, err}
	}
	go read()
	timer := time.NewTimer(stdioProbeWait)
	defer timer.Stop()
	asked, discoverPending := false, true
	initialize := func() error {
		if asked {
			return nil
		}
		asked = true
		if err := send(1, "initialize", initializeParams()); err != nil {
			return errors.Join(errProbeEndedChild, err)
		}
		return nil
	}
	for {
		select {
		case <-timer.C:
			// A failed write shows in the pending read as well.
			_ = initialize()
		case reply := <-replies:
			if reply.err != nil {
				if ctx.Err() == nil {
					select {
					case <-s.done:
						return errors.Join(errProbeEndedChild, reply.err)
					case <-time.After(time.Second):
					}
				}
				return reply.err
			}
			if responseIDMatches(reply.frame.ID, 1) {
				if discoverPending {
					s.staleID = probeID
				}
				err := s.finishInitialize(agent, reply.frame)
				if err == nil && discoverPending {
					// It ignored the probe, so the next start need not wait.
					rememberLegacyChild(agent)
				}
				return err
			}
			discoverPending = false
			if reply.frame.Error == nil && isModernDiscovery(reply.frame.Result) {
				if asked {
					s.staleID = 1
				}
				s.modern, s.initializeResult = true, cloneMap(reply.frame.Result)
				return nil
			}
			go read()
			if err := initialize(); err != nil {
				return err
			}
		}
	}
}

func (s *stdioClient) finishInitialize(agent supervisor.Agent, reply rpcResponse) error {
	if reply.Error != nil {
		return fmt.Errorf("mcp child %q initialize: %s", agent.Ref, reply.Error.Message)
	}
	if err := s.enc.Encode(rpcRequest{JSONRPC: "2.0", Method: "notifications/initialized", Params: map[string]any{}}); err != nil {
		return err
	}
	s.initializeResult = cloneMap(reply.Result)
	return nil
}

// wire is the definition's own choice, or what the probe found.
func (s *streamableSession) wire() childWire {
	if chosen := childWireFor(s.agent); chosen != wireAuto {
		return chosen
	}
	return s.decided
}

// probeModern asks a remote child which generation it speaks. Only a failure
// that says nothing about the protocol is an error; every other answer leaves
// the decision to initialize, which then reports the server's own words.
func (s *streamableSession) probeModern(ctx context.Context) (bool, error) {
	if knownLegacyChild(s.agent) {
		return false, nil
	}
	limit := httpProbeLimit
	if deadline, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(deadline)/2)
	}
	probe, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	state := s.requestStateLocked()
	state.agent.ProtocolVersion, state.protocolVersion = modernProtocolVersion, modernProtocolVersion
	result, _, err := s.rpc(probe, rpcRequest{JSONRPC: "2.0", ID: probeID, Method: "server/discover"}, state)
	if err == nil {
		return isModernDiscovery(result), nil
	}
	var status *httpStatusError
	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.As(err, &status) && status.status != http.StatusUnauthorized, reusableRPCError(err):
		return false, nil
	case IsAuthorizationRequired(err):
		return false, err
	case probe.Err() != nil:
		// Forgotten again if initialize fails too.
		rememberLegacyChild(s.agent)
		return false, nil
	}
	var transport interface{ Timeout() bool }
	if errors.As(err, &transport) {
		return false, err
	}
	return false, nil
}
