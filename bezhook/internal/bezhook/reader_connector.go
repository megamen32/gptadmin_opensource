package bezhook

import (
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/fatedier/frp/client"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	frpnet "github.com/fatedier/frp/pkg/util/net"
)

// FRP's default WSS connector skips certificate verification without a CA file.
type readerConnector struct {
	ctx    context.Context
	cancel context.CancelFunc
	cfg    *v1.ClientCommonConfig
	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
}

func newReaderConnector(ctx context.Context, cfg *v1.ClientCommonConfig) client.Connector {
	ctx, cancel := context.WithCancel(ctx)
	return &readerConnector{ctx: ctx, cancel: cancel, cfg: cfg, conns: make(map[net.Conn]struct{})}
}
func (c *readerConnector) Open() error { return nil }
func (c *readerConnector) Close() error {
	c.mu.Lock()
	c.closed = true
	c.cancel()
	conns := make([]net.Conn, 0, len(c.conns))
	for conn := range c.conns {
		conns = append(conns, conn)
	}
	clear(c.conns)
	c.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	return nil
}

type readerConn struct {
	net.Conn
	raw   net.Conn
	owner *readerConnector
	once  sync.Once
}

// A TLS close-notify resets the write deadline; close the socket after the WebSocket close frame.
type readerTransport struct{ net.Conn }

func (c readerTransport) Close() error {
	if conn, ok := c.Conn.(*tls.Conn); ok {
		return conn.NetConn().Close()
	}
	return c.Conn.Close()
}

const closeWriteTimeout = 250 * time.Millisecond

func (c *readerConn) Close() error {
	var err error
	c.once.Do(func() {
		_ = c.raw.SetWriteDeadline(time.Now().Add(closeWriteTimeout))
		err = c.Conn.Close()
		_ = c.raw.Close()
		c.owner.mu.Lock()
		delete(c.owner.conns, c.raw)
		c.owner.mu.Unlock()
	})
	return err
}
func (c *readerConnector) Connect() (net.Conn, error) {
	addr := net.JoinHostPort(c.cfg.ServerAddr, strconv.Itoa(c.cfg.ServerPort))
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: &tls.Config{ServerName: c.cfg.Transport.TLS.ServerName, MinVersion: tls.VersionTLS12}}
	conn, err := d.DialContext(c.ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	conn = readerTransport{conn}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		conn.Close()
		return nil, net.ErrClosed
	}
	c.conns[conn] = struct{}{}
	c.mu.Unlock()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	_, ws, err := frpnet.DialHookWebsocket("wss", c.cfg.Transport.TLS.ServerName)(c.ctx, conn, addr)
	if err != nil {
		c.mu.Lock()
		delete(c.conns, conn)
		c.mu.Unlock()
		conn.Close()
		return nil, err
	}
	_ = ws.SetDeadline(time.Time{})
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		ws.Close()
		return nil, net.ErrClosed
	}
	c.mu.Unlock()
	return &readerConn{Conn: ws, raw: conn, owner: c}, nil
}
