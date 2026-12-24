package meshlink

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	// OpenBudget covers a cold connection, a relay handshake included.
	OpenBudget = 3 * time.Second
	// RetryAfter is how long commands skip a peer after a failed opening.
	// The next attempt runs beside a command, never in front of it.
	RetryAfter = 5 * time.Second
)

// Stats counts what happened to the requests offered to one peer.
type Stats struct {
	Delivered  uint64    `json:"delivered"`
	Unanswered uint64    `json:"unanswered"`
	Fallback   uint64    `json:"fallback"`
	Down       bool      `json:"down"`
	LastError  string    `json:"last_error,omitempty"`
	LastAt     time.Time `json:"last_at,omitzero"`
}

type peerState struct {
	Stats
	retryAt time.Time
	probing bool
}

// admission is the whole routing decision for one request.
func admission(state peerState, now time.Time) (open, probe bool) {
	if !state.Down {
		return true, false
	}
	return false, !state.probing && !now.Before(state.retryAt)
}

func opened(state peerState, now time.Time, err error) peerState {
	state.probing, state.LastAt = false, now
	if err == nil {
		state.Down, state.LastError = false, ""
		return state
	}
	state.Down, state.LastError, state.retryAt = true, err.Error(), now.Add(RetryAfter)
	return state
}

// Router sends requests to peer Hubs over the local meshd.
type Router struct {
	socket string
	mu     sync.Mutex
	peers  map[string]peerState
}

func NewRouter(socket string) *Router {
	return &Router{socket: socket, peers: map[string]peerState{}}
}

func (r *Router) update(peer string, change func(peerState) peerState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.peers[peer] = change(r.peers[peer])
}

// Stats returns the counters of every peer that was offered a request.
func (r *Router) Stats() map[string]Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]Stats, len(r.peers))
	for peer, state := range r.peers {
		out[peer] = state.Stats
	}
	return out
}

// Path reports the current iroh route to the peer.
func (r *Router) Path(ctx context.Context, peer string) (*Path, error) {
	return CurrentPath(ctx, r.socket, peer)
}

// Probe opens and closes one stream, and records the result.
func (r *Router) Probe(ctx context.Context, peer string) error {
	conn, err := Dial(ctx, r.socket, peer, OpenBudget)
	r.update(peer, func(state peerState) peerState { return opened(state, time.Now(), err) })
	if err == nil {
		_ = conn.Close()
	}
	return err
}

func (r *Router) open(ctx context.Context, peer string) (net.Conn, error) {
	r.mu.Lock()
	state := r.peers[peer]
	open, probe := admission(state, time.Now())
	state.probing = state.probing || probe
	if !open {
		state.Fallback++
	}
	r.peers[peer] = state
	r.mu.Unlock()
	if probe {
		go func() { _ = r.Probe(context.Background(), peer) }()
	}
	if !open {
		return nil, fmt.Errorf("%w: peer is down: %s", ErrNotOpened, state.LastError)
	}
	conn, err := Dial(ctx, r.socket, peer, OpenBudget)
	if err != nil && ctx.Err() != nil {
		return nil, err // The caller left; that says nothing about the peer.
	}
	r.update(peer, func(state peerState) peerState {
		if err != nil {
			state.Fallback++
		}
		return opened(state, time.Now(), err)
	})
	return conn, err
}

// Do delivers one request at most once. An error wrapping ErrNotOpened means
// nothing was sent; after beforeSend ran, any other error means the owner may
// already have executed the request.
func (r *Router) Do(request *http.Request, peer string, timeout time.Duration, beforeSend func()) (*http.Response, error) {
	conn, err := r.open(request.Context(), peer)
	if err != nil {
		return nil, err
	}
	beforeSend()
	request.GetBody = nil
	response, err := oneRequestClient(conn, timeout).Do(request)
	if err != nil {
		_ = conn.Close()
	}
	r.update(peer, func(state peerState) peerState {
		if err != nil {
			state.Unanswered, state.LastError, state.LastAt = state.Unanswered+1, err.Error(), time.Now()
			return state
		}
		state.Delivered++
		return state
	})
	return response, err
}

// A stream serves exactly one request: an idle one could die unnoticed and
// turn the next command into an unknown outcome.
func oneRequestClient(conn net.Conn, timeout time.Duration) *http.Client {
	once := make(chan net.Conn, 1)
	once <- conn
	return &http.Client{Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				select {
				case conn := <-once:
					return conn, nil
				default:
					return nil, errors.New("mesh stream is already used")
				}
			}}}
}
