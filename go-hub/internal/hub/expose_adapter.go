package hub

import (
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/bezhook/edge"
	"github.com/megamen32/gptadmin/bezhook/publisher"
)

// The publish slot of a machine chooses who carries its links to the Internet.
// "bezhook" is the Hub's own wildcard gateway. Any other provider gets a tunnel
// to a loopback listener of this Hub that serves exactly one link, so visitors
// meet the same sign-in, expiry and revocation on every provider.
const (
	publishSlot     = "publish"
	ownPublishRoute = "bezhook"
	adapterWatch    = 2 * time.Second
)

// exposeTunnels are the provider tunnels this Hub process keeps open.
type exposeTunnels struct {
	mu      sync.Mutex
	process string // names this process in the grants it opened
	open    map[string]context.CancelFunc
	closed  bool
}

func (t *exposeTunnels) opener() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.process == "" {
		t.process = strings.ToLower(rand.Text())
	}
	return t.process
}

func (t *exposeTunnels) add(id string, cancel context.CancelFunc) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	if t.open == nil {
		t.open = map[string]context.CancelFunc{}
	}
	t.open[id] = cancel
	return true
}

func (t *exposeTunnels) stop(id string) {
	t.mu.Lock()
	cancel := t.open[id]
	delete(t.open, id)
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (t *exposeTunnels) close() {
	t.mu.Lock()
	open := t.open
	t.open, t.closed = nil, true
	t.mu.Unlock()
	for _, cancel := range open {
		cancel()
	}
}

// exposeOpener is "<node>/<process>" for this Hub process.
func (s *Server) exposeOpener() string { return s.orderedNodeID() + "/" + s.exposeTunnels.opener() }

// publishRoute resolves the publish slot of one machine.
func (s *Server) publishRoute(target string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings := mapValue(s.settings.Values["preferred_slots"])
	local := ""
	if agent := s.agents[target]; agent != nil {
		local = localSlotChoice(firstString(agent.Meta, "slot_choices"), publishSlot)
	}
	return effectiveSlot(publishSlot, firstString(mapValue(settings["defaults"]), publishSlot), firstString(mapValue(settings[target]), publishSlot), local)
}

// exposeAdapter names the external provider of a machine, or "" for the own gateway.
func (s *Server) exposeAdapter(target string) string {
	if route := s.publishRoute(target); route != ownPublishRoute && route != "disabled" {
		return route
	}
	return ""
}

// openExposeTunnel starts the provider for one link and returns its address.
func (s *Server) openExposeTunnel(g exposeGrant) (exposeGrant, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return g, err
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(g.Expires, 0))
	if !s.exposeTunnels.add(g.ID, cancel) {
		cancel()
		_ = listener.Close()
		return g, context.Canceled
	}
	server := &http.Server{Handler: s.exposeRuntime.GrantHandler(g, s.exposeIngressAdapters()), ReadHeaderTimeout: 20 * time.Second}
	context.AfterFunc(ctx, func() { _ = server.Close(); s.stopExposeRun(g.ID) })
	go func() { _ = server.Serve(listener) }()
	host, err := edge.Open(ctx, g.Adapter, listener.Addr().(*net.TCPAddr).Port, func(host string) { s.moveExposure(g.ID, host) })
	if err != nil {
		return g, err
	}
	go s.watchExposeTunnel(ctx, g.ID)
	g.Address, g.Opener = host, s.exposeOpener()
	return g, nil
}

// watchExposeTunnel closes the tunnel of a link that another Hub revoked.
func (s *Server) watchExposeTunnel(ctx context.Context, id string) {
	tick := time.NewTicker(adapterWatch)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if state, err := s.exposures.view(); err == nil && !publisher.Live(state.Grants[id], s.now().Unix()) {
				s.exposeTunnels.stop(id)
				return
			}
		}
	}
}

// moveExposure records the new address of a restarted free tunnel.
func (s *Server) moveExposure(id, host string) {
	_ = s.exposures.update(func(st *exposeState) error {
		*st = publisher.Placed(*st, exposeGrant{ID: id, Address: host, Opener: s.exposeOpener()})
		return nil
	})
}

// dropDeadTunnels revokes the links whose tunnel died with an
// earlier process of this Hub: their address can never answer again. Links of a
// live peer Hub carry that peer's node name and are left alone.
func (s *Server) dropDeadTunnels() {
	mine := s.exposeOpener()
	node, _, _ := strings.Cut(mine, "/")
	s.exposures.mu.Lock()
	state, err := s.exposures.read() // view would create the file on a mere list
	s.exposures.mu.Unlock()
	if err != nil {
		return
	}
	dead := []string{}
	for id, g := range state.Grants {
		if g.Adapter != "" && g.Opener != mine && strings.HasPrefix(g.Opener, node+"/") && publisher.Live(g, s.now().Unix()) {
			dead = append(dead, id)
		}
	}
	if len(dead) == 0 {
		return
	}
	_ = s.exposures.update(func(st *exposeState) error {
		for _, id := range dead {
			*st, _ = publisher.Revoke(*st, id, st.Grants[id].Owner)
		}
		return nil
	})
}
