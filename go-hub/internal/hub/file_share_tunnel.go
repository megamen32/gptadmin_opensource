package hub

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"net/url"
	"path"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const fileShareAttachPath = "/admin/api/nodes/file-stream"

type fileShareRendezvous struct {
	target string
	ctx    context.Context
	conn   chan net.Conn
}

func (s *Server) acceptFileShareStream(w http.ResponseWriter, r *http.Request) {
	member := s.nodeMemberAuth(r)
	if member == nil || member.State == nodeStateDisabled {
		http.Error(w, "node credential required", http.StatusUnauthorized)
		return
	}
	ticket := r.Header.Get("X-GPTAdmin-File-Stream")
	value, ok := s.fileShareStreams.Load(ticket)
	if !ok || value.(*fileShareRendezvous).target != member.Name || !s.fileShareStreams.CompareAndDelete(ticket, value) {
		http.NotFound(w, r)
		return
	}
	waiting := value.(*fileShareRendezvous)
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn := websocket.NetConn(waiting.ctx, ws, websocket.MessageBinary)
	select {
	case waiting.conn <- conn:
	case <-waiting.ctx.Done():
		conn.Close()
	}
}

func (s *Server) fileShareTransport(request *http.Request, owner *nodeConn) *http.Transport {
	return &http.Transport{
		DisableKeepAlives:  true,
		DisableCompression: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			waiting := &fileShareRendezvous{target: owner.name, ctx: request.Context(), conn: make(chan net.Conn)}
			ticket := rand.Text()
			s.fileShareStreams.Store(ticket, waiting)
			defer s.fileShareStreams.Delete(ticket)
			if err := owner.write(nodeConnFrame{Op: "file_stream", ID: ticket}); err != nil {
				return nil, err
			}
			timer := time.NewTimer(20 * time.Second)
			defer timer.Stop()
			select {
			case conn := <-waiting.conn:
				return conn, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-owner.done:
				return nil, errors.New("executor disconnected")
			case <-timer.C:
				return nil, errors.New("executor did not attach file stream")
			}
		},
	}
}

func (s *Server) attachFileShareStream(ctx context.Context, writer, key string, client *http.Client, ticket string) {
	endpoint, err := url.Parse(nodeConnDialURL(writer))
	if err != nil || endpoint.Host == "" {
		return
	}
	endpoint.Path = fileShareAttachPath
	ws, _, err := websocket.Dial(ctx, endpoint.String(), &websocket.DialOptions{
		HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + key}, "X-GPTAdmin-File-Stream": {ticket}},
	})
	if err != nil {
		return
	}
	conn := &fileShareTunnelConn{Conn: websocket.NetConn(ctx, ws, websocket.MessageBinary), done: make(chan struct{})}
	defer conn.Close()
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path.Dir(r.URL.Path)+"/" != fileSharePath {
			http.NotFound(w, r)
			return
		}
		s.httpFileShare(w, r)
	})}
	server.SetKeepAlivesEnabled(false)
	_ = server.Serve(&fileShareTunnelListener{conn: conn, ctx: ctx})
}

type fileShareTunnelConn struct {
	net.Conn
	done chan struct{}
	once sync.Once
}

func (c *fileShareTunnelConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

type fileShareTunnelListener struct {
	conn     *fileShareTunnelConn
	ctx      context.Context
	accepted bool
}

func (l *fileShareTunnelListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return l.conn, nil
	}
	select {
	case <-l.conn.done:
	case <-l.ctx.Done():
	}
	return nil, net.ErrClosed
}

func (l *fileShareTunnelListener) Close() error   { return l.conn.Close() }
func (l *fileShareTunnelListener) Addr() net.Addr { return l.conn.LocalAddr() }
