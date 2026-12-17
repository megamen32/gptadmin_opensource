// Package readertransport attaches FRP client plugin connections to an owned listener.
package readertransport

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	plugin "github.com/fatedier/frp/pkg/plugin/client"
)

// PluginType is selected explicitly in the managed Reader proxy configuration.
const PluginType = "bezhands-managed-reader"

// UntrustedAddr identifies proxied Reader traffic without asserting a client IP.
// Its stable, non-IP spelling makes existing per-Server rate limits share one bucket.
type UntrustedAddr struct{}

func (UntrustedAddr) Network() string { return "reader-proxy" }
func (UntrustedAddr) String() string  { return "reader-untrusted" }

var registry = struct {
	sync.Mutex
	listeners map[string]*Listener
}{listeners: make(map[string]*Listener)}

func init() { plugin.Register(PluginType, newPlugin) }

// Listener is an in-process listener owned by the Server, not a network port.
type Listener struct {
	name   string
	conns  chan net.Conn
	done   chan struct{}
	mu     sync.Mutex
	closed bool
	active map[*connection]struct{}
}

// Listen registers one process-owned destination until ctx is cancelled or Close is called.
func Listen(ctx context.Context, name string) (*Listener, error) {
	if ctx == nil || name == "" {
		return nil, errors.New("context and proxy name required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l := &Listener{name: name, conns: make(chan net.Conn), done: make(chan struct{}), active: make(map[*connection]struct{})}
	registry.Lock()
	if _, exists := registry.listeners[name]; exists {
		registry.Unlock()
		return nil, errors.New("proxy name already registered")
	}
	registry.listeners[name] = l
	registry.Unlock()
	go func() {
		select {
		case <-ctx.Done():
			_ = l.Close()
		case <-l.done:
		}
	}()
	return l, nil
}

func (l *Listener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case c := <-l.conns:
		return c, nil
	}
}

func (l *Listener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	close(l.done)
	active := make([]*connection, 0, len(l.active))
	for c := range l.active {
		active = append(active, c)
	}
	l.mu.Unlock()
	for _, c := range active {
		_ = c.Close()
	}
	registry.Lock()
	if registry.listeners[l.name] == l {
		delete(registry.listeners, l.name)
	}
	registry.Unlock()
	return nil
}

func (l *Listener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4zero, Port: 0} }

type connection struct {
	stream     io.ReadWriteCloser
	underlying net.Conn
	remote     net.Addr
	local      net.Addr
	owner      *Listener
	plugin     *adapter
	once       sync.Once
}

func (c *connection) Read(b []byte) (int, error)  { return c.stream.Read(b) }
func (c *connection) Write(b []byte) (int, error) { return c.stream.Write(b) }
func (c *connection) Close() error {
	var err error
	c.once.Do(func() {
		_ = c.underlying.Close()
		err = c.stream.Close()
		c.owner.mu.Lock()
		delete(c.owner.active, c)
		c.owner.mu.Unlock()
		c.plugin.mu.Lock()
		delete(c.plugin.active, c)
		c.plugin.mu.Unlock()
	})
	return err
}
func (c *connection) LocalAddr() net.Addr                { return c.local }
func (c *connection) RemoteAddr() net.Addr               { return c.remote }
func (c *connection) SetDeadline(t time.Time) error      { return c.underlying.SetDeadline(t) }
func (c *connection) SetReadDeadline(t time.Time) error  { return c.underlying.SetReadDeadline(t) }
func (c *connection) SetWriteDeadline(t time.Time) error { return c.underlying.SetWriteDeadline(t) }

type adapter struct {
	listener *Listener
	mu       sync.Mutex
	closed   bool
	active   map[*connection]struct{}
}

func newPlugin(ctx plugin.PluginContext, _ v1.ClientPluginOptions) (plugin.Plugin, error) {
	registry.Lock()
	l := registry.listeners[ctx.Name]
	registry.Unlock()
	if l == nil {
		return nil, errors.New("managed listener not registered")
	}
	return &adapter{listener: l, active: make(map[*connection]struct{})}, nil
}
func (*adapter) Name() string { return PluginType }
func (a *adapter) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	active := make([]*connection, 0, len(a.active))
	for c := range a.active {
		active = append(active, c)
	}
	a.mu.Unlock()
	for _, c := range active {
		_ = c.Close()
	}
	return nil
}
func (a *adapter) Handle(ctx context.Context, info *plugin.ConnectionInfo) {
	if info == nil || info.Conn == nil || info.UnderlyingConn == nil {
		return
	}
	local := info.DstAddr
	if local == nil {
		local = &net.TCPAddr{IP: net.IPv4zero}
	}
	c := &connection{stream: info.Conn, underlying: info.UnderlyingConn, remote: UntrustedAddr{}, local: local, owner: a.listener, plugin: a}
	l := a.listener
	a.mu.Lock()
	l.mu.Lock()
	if l.closed || a.closed {
		l.mu.Unlock()
		a.mu.Unlock()
		_ = c.Close()
		return
	}
	l.active[c] = struct{}{}
	a.active[c] = struct{}{}
	l.mu.Unlock()
	a.mu.Unlock()
	select {
	case l.conns <- c:
	case <-l.done:
		_ = c.Close()
	case <-ctx.Done():
		_ = c.Close()
	}
}
