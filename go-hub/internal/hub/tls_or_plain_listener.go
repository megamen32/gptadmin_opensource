package hub

import (
	"crypto/tls"
	"net"
	"sync"
	"time"
)

const (
	tlsHandshakeRecord = 0x16
	firstByteTimeout   = 10 * time.Second // as ReadHeaderTimeout for plain HTTP
	closingByteTimeout = time.Second
	acceptRetryDelay   = 50 * time.Millisecond
)

// tlsOrPlainListener serves TLS and plain HTTP on one socket. The first byte of
// a connection tells them apart: HTTP never starts with a TLS record type.
type tlsOrPlainListener struct {
	net.Listener
	config *tls.Config
	ready  chan net.Conn
	done   chan struct{} // closed after the last accepted connection is handed on
	err    error

	mu      sync.Mutex
	closing bool
	waiting map[net.Conn]struct{}
	pending sync.WaitGroup
}

func newTLSOrPlainListener(listener net.Listener, config *tls.Config) *tlsOrPlainListener {
	l := &tlsOrPlainListener{Listener: listener, config: config, ready: make(chan net.Conn),
		done: make(chan struct{}), waiting: map[net.Conn]struct{}{}}
	go l.run()
	return l
}

func (l *tlsOrPlainListener) run() {
	defer close(l.done)
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			if temporary, ok := err.(interface{ Temporary() bool }); ok && temporary.Temporary() {
				time.Sleep(acceptRetryDelay)
				continue
			}
			l.err = err
			l.pending.Wait()
			return
		}
		l.pending.Go(func() { l.sort(conn) })
	}
}

// sort hands a connection on after its first byte, so a silent client cannot
// hold up the others.
func (l *tlsOrPlainListener) sort(conn net.Conn) {
	l.mu.Lock()
	timeout := firstByteTimeout
	if l.closing {
		timeout = closingByteTimeout
	}
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	l.waiting[conn] = struct{}{}
	l.mu.Unlock()

	first := make([]byte, 1)
	_, err := conn.Read(first)

	l.mu.Lock()
	delete(l.waiting, conn)
	l.mu.Unlock()
	if err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	var sorted net.Conn = &startedConn{Conn: conn, first: first}
	if first[0] == tlsHandshakeRecord {
		sorted = tls.Server(sorted, l.config)
	}
	l.ready <- sorted
}

// Accept keeps returning connections that were taken from the socket before
// Close; only then does it report the listener's own error.
func (l *tlsOrPlainListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ready:
		return conn, nil
	case <-l.done:
		return nil, l.err
	}
}

func (l *tlsOrPlainListener) Close() error {
	l.mu.Lock()
	l.closing = true
	for conn := range l.waiting {
		_ = conn.SetReadDeadline(time.Now().Add(closingByteTimeout))
	}
	l.mu.Unlock()
	return l.Listener.Close()
}

// startedConn returns the byte that was read to recognize the protocol.
type startedConn struct {
	net.Conn
	first []byte
}

func (c *startedConn) Read(p []byte) (int, error) {
	if len(c.first) > 0 && len(p) > 0 {
		n := copy(p, c.first)
		c.first = c.first[n:]
		return n, nil
	}
	return c.Conn.Read(p)
}

// CloseWrite lets http.Server finish a refused request without a reset.
func (c *startedConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}
