// Package meshlink carries byte streams between two Hubs through the local
// meshd. It decides nothing about rights: a caller keeps its own bearer and
// the owner authorizes it exactly as on any other route.
package meshlink

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Service is the name both ends register in meshd's stream_services.
const Service = "gptadmin-hub"

const (
	// MaxOpenBudget mirrors the ceiling meshd accepts.
	MaxOpenBudget   = 15 * time.Second
	maxHead         = 4 << 10
	maxReply        = 64 << 10
	prefaceDeadline = 5 * time.Second
)

// ErrNotOpened means the peer's service never received a byte, so the same
// request may still be sent another way.
var ErrNotOpened = errors.New("mesh stream was not opened")

// Path is the route iroh currently selected to a peer.
type Path struct {
	Kind   string `json:"kind"`
	Remote string `json:"remote,omitempty"`
	RTTMs  uint64 `json:"rtt_ms"`
}

// PeerID accepts only the canonical spelling of an iroh endpoint identity.
func PeerID(value string) bool {
	raw, err := hex.DecodeString(value)
	return err == nil && len(raw) == 32 && value == strings.ToLower(value)
}

func requestHead(path string, query url.Values) string {
	return "GET " + path + "?" + query.Encode() + " HTTP/1.1\r\nHost: meshd\r\nConnection: close\r\n\r\n"
}

func dialLocal(ctx context.Context, socket string, deadline time.Time) (net.Conn, error) {
	conn, err := (&net.Dialer{Deadline: deadline}).DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	return conn, conn.SetDeadline(deadline)
}

// Dial opens one stream to the peer's Hub. Success means the remote meshd
// already connected that Hub's socket; any error wraps ErrNotOpened.
func Dial(ctx context.Context, socket, peer string, budget time.Duration) (net.Conn, error) {
	if !PeerID(peer) || budget <= 0 || budget > MaxOpenBudget {
		return nil, fmt.Errorf("%w: invalid peer or budget", ErrNotOpened)
	}
	// The daemon answers inside the budget; the margin covers its own reply.
	conn, err := dialLocal(ctx, socket, time.Now().Add(budget+time.Second))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotOpened, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	head, err := exchangeHead(conn, requestHead("/v1/stream", url.Values{
		"peer": {peer}, "service": {Service}, "budget_ms": {strconv.FormatInt(budget.Milliseconds(), 10)},
	}))
	if !stop() && err == nil {
		err = context.Cause(ctx)
	}
	if err == nil && !strings.HasPrefix(head, "HTTP/1.1 101 ") {
		status, _, _ := strings.Cut(head, "\r\n")
		err = fmt.Errorf("meshd answered %q", status)
	}
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: %v", ErrNotOpened, err)
	}
	return conn, nil
}

func exchangeHead(conn net.Conn, request string) (string, error) {
	if _, err := io.WriteString(conn, request); err != nil {
		return "", err
	}
	return readUntil(conn, "\r\n\r\n", maxHead)
}

// readUntil never reads past the delimiter: what follows belongs to the
// caller of the stream. Heads are short, so single-byte reads are fine.
func readUntil(r io.Reader, delimiter string, limit int) (string, error) {
	var out bytes.Buffer
	one := make([]byte, 1)
	for out.Len() < limit {
		if _, err := io.ReadFull(r, one); err != nil {
			return "", err
		}
		out.WriteByte(one[0])
		if bytes.HasSuffix(out.Bytes(), []byte(delimiter)) {
			return out.String(), nil
		}
	}
	return "", errors.New("header is too large")
}

// CurrentPath reports how meshd reaches the peer now; nil when it holds no
// connection to it.
func CurrentPath(ctx context.Context, socket, peer string) (*Path, error) {
	if !PeerID(peer) {
		return nil, errors.New("invalid peer")
	}
	conn, err := dialLocal(ctx, socket, time.Now().Add(2*time.Second))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, requestHead("/v1/path", url.Values{"peer": {peer}})); err != nil {
		return nil, err
	}
	response, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, maxReply)), nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var reply struct {
		Path *Path `json:"path"`
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("meshd answered %d", response.StatusCode)
	}
	err = json.NewDecoder(response.Body).Decode(&reply)
	return reply.Path, err
}

// peerAddr names the remote Hub in RemoteAddr. It must never read as an IP,
// least of all a loopback one.
type peerAddr string

func (peerAddr) Network() string  { return "mesh" }
func (a peerAddr) String() string { return "mesh-" + string(a) + ":0" }

type peerConn struct {
	net.Conn
	peer string
}

func (c peerConn) RemoteAddr() net.Addr { return peerAddr(c.peer) }

type listener struct {
	net.Listener
	ready  chan net.Conn
	closed chan struct{}
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ready:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *listener) Addr() net.Addr { return peerAddr("local") }

// Listen receives the streams the local meshd accepted for this Hub. Only the
// account that owns the private socket can reach it; allow rejects peers that
// are no longer enrolled.
func Listen(socket string, allow func(peer string) bool) (net.Listener, error) {
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	local, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	// A successor process binds the same path while this one drains; closing
	// here must not unlink the successor's socket.
	local.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0600); err != nil {
		_ = local.Close()
		return nil, err
	}
	l := &listener{Listener: local, ready: make(chan net.Conn), closed: make(chan struct{})}
	go l.receive(allow)
	return l, nil
}

func (l *listener) receive(allow func(string) bool) {
	defer close(l.closed)
	for {
		conn, err := l.Listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Out of descriptors, for example: keep the route, do not spin.
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go l.admit(conn, allow)
	}
}

func (l *listener) admit(conn net.Conn, allow func(string) bool) {
	peer, err := readPreface(conn)
	if err != nil || !allow(peer) {
		_ = conn.Close()
		return
	}
	select {
	case l.ready <- peerConn{Conn: conn, peer: peer}:
	case <-l.closed:
		_ = conn.Close()
	}
}

func readPreface(conn net.Conn) (string, error) {
	if err := conn.SetDeadline(time.Now().Add(prefaceDeadline)); err != nil {
		return "", err
	}
	line, err := readUntil(conn, "\n", maxHead)
	if err != nil {
		return "", err
	}
	var preface struct {
		Peer    string `json:"peer"`
		Service string `json:"service"`
	}
	if err := json.Unmarshal([]byte(line), &preface); err != nil {
		return "", err
	}
	if preface.Service != Service || !PeerID(preface.Peer) {
		return "", errors.New("unexpected mesh stream preface")
	}
	return preface.Peer, conn.SetDeadline(time.Time{})
}
