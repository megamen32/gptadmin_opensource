package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/sdk/operation/transport"
)

// OriginalTransportConfig enables both routes together. MeshD must forward
// bezhands-original-v1 to ServiceSocket, not to its own control socket.
type OriginalTransportConfig struct {
	Enabled                             bool
	ServiceSocket, MeshDSocket, HubPeer string
	Listen, Certificate, Key, HubCA     string
	HubCertificateSHA256                string
	OfferPrivateKeyFile                 string
	MaxFrameBytes                       int64
	Timeout                             time.Duration
}

func originalTransportFromEnv(get func(string) string) OriginalTransportConfig {
	value := func(name string) string { return get("SHELLMCP_ORIGINAL_" + name) }
	if value("ENABLED") != "1" {
		return OriginalTransportConfig{}
	}
	limit, _ := strconv.ParseInt(value("MAX_FRAME_BYTES"), 10, 64)
	timeout, _ := time.ParseDuration(value("TIMEOUT"))
	return OriginalTransportConfig{
		Enabled: true, MaxFrameBytes: limit, Timeout: timeout,
		ServiceSocket: value("SERVICE_SOCKET"), MeshDSocket: value("MESHD_SOCKET"), HubPeer: value("HUB_PEER"),
		Listen: value("LISTEN"), Certificate: value("CERT_FILE"), Key: value("KEY_FILE"),
		HubCA: value("HUB_CA_FILE"), HubCertificateSHA256: value("HUB_CERT_SHA256"),
		OfferPrivateKeyFile: value("OFFER_PRIVATE_KEY_FILE"),
	}
}

var errOriginalTransport = errors.New("original transport requires ready native admission, private MeshD sockets, an X25519 offer key, pinned mutual TLS, frame limit (1..1048576 bytes) and timeout (0..1m]")

func originalPin(value string) ([32]byte, error) {
	var pin [32]byte
	if len(value) != 64 {
		return pin, errOriginalTransport
	}
	if _, err := hex.Decode(pin[:], []byte(value)); err != nil || hex.EncodeToString(pin[:]) != value || pin == [32]byte{} {
		return pin, errOriginalTransport
	}
	return pin, nil
}

func (c OriginalTransportConfig) validate() error {
	addr, err := netip.ParseAddrPort(c.Listen)
	if err != nil || addr.Port() == 0 || c.MaxFrameBytes <= 0 || c.MaxFrameBytes > 1<<20 ||
		c.Timeout <= 0 || c.Timeout > time.Minute || c.ServiceSocket == c.MeshDSocket {
		return errOriginalTransport
	}
	for _, path := range []string{c.ServiceSocket, c.MeshDSocket, c.Certificate, c.Key, c.HubCA, c.OfferPrivateKeyFile} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return errOriginalTransport
		}
	}
	if _, err = originalPin(c.HubPeer); err != nil {
		return err
	}
	_, err = originalPin(c.HubCertificateSHA256)
	return err
}

func (c OriginalTransportConfig) serverTLS(pin [32]byte) (*tls.Config, error) {
	pair, err := tls.LoadX509KeyPair(c.Certificate, c.Key)
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(c.HubCA)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errOriginalTransport
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.VerifiedChains) == 0 || len(cs.PeerCertificates) == 0 || sha256.Sum256(cs.PeerCertificates[0].Raw) != pin {
				return errOriginalTransport
			}
			return nil
		},
	}, nil
}

func loadOriginalOfferKey(path string) (transport.Opener, error) {
	f, err := os.Open(path)
	if err != nil {
		return transport.Opener{}, err
	}
	defer f.Close()
	var raw [32]byte
	defer clear(raw[:])
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != int64(len(raw)) {
		return transport.Opener{}, errors.New("original offer key requires an owner-only file of 32 raw X25519 private key bytes")
	}
	if _, err := io.ReadFull(f, raw[:]); err != nil {
		return transport.Opener{}, err
	}
	return transport.NewOpener(raw)
}

func (s *Server) serveWithOriginalTransport(parent context.Context, c OriginalTransportConfig) error {
	if c.validate() != nil || !s.OriginalCommandReady() || s.hub == nil || s.cfg.LocalAuthorityConfig != "" {
		return errOriginalTransport
	}
	opener, err := loadOriginalOfferKey(c.OfferPrivateKeyFile)
	if err != nil {
		return err
	}
	pin, _ := originalPin(c.HubCertificateSHA256)
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	mesh, err := openOriginalSocket(c)
	if err != nil {
		return err
	}
	defer mesh.Close()
	secure, err := c.serverTLS(pin)
	if err != nil {
		return err
	}
	listener, err := tls.Listen("tcp", c.Listen, secure)
	if err != nil {
		return err
	}
	defer listener.Close()
	in := OriginalIngress{Executor: s, OfferOpener: opener, HubPeer: c.HubPeer, HubCertificateSHA256: pin, MaxFrameBytes: c.MaxFrameBytes}
	https := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: c.Timeout, ReadTimeout: c.Timeout, WriteTimeout: c.Timeout, IdleTimeout: c.Timeout,
		MaxHeaderBytes: 16 << 10,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			request, done := context.WithTimeout(r.Context(), c.Timeout)
			defer done()
			in.ServeHTTP(w, r.WithContext(request))
		}),
	}
	// Bind both endpoints before starting polling. Failure of any serving loop
	// cancels the others; join admission before the node stops callbacks.
	var loops sync.WaitGroup
	results := make(chan error, 3)
	loops.Go(func() { results <- https.Serve(listener) })
	loops.Go(func() { results <- in.serveOriginalMesh(ctx, mesh, c) })
	loops.Go(func() { results <- s.serveExecutor(ctx) })
	select {
	case err = <-results:
	case <-parent.Done():
	}
	cancel()
	mesh.Close()
	drain, stop := context.WithTimeout(context.Background(), c.Timeout)
	defer stop()
	if https.Shutdown(drain) != nil {
		https.Close()
	}
	loops.Wait()
	return err
}

func (in OriginalIngress) serveOriginalMesh(ctx context.Context, listener *net.UnixListener, c OriginalTransportConfig) error {
	var handlers sync.WaitGroup
	defer handlers.Wait()
	slots := make(chan struct{}, maxOperationCallbacks)
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
			handlers.Go(func() {
				defer func() { <-slots }()
				request, cancel := context.WithTimeout(ctx, c.Timeout)
				defer cancel()
				endpoint := in
				endpoint.AuthenticateMeshD = func(peer *net.UnixConn) error {
					return authenticateOriginalDaemon(request, peer, c.MeshDSocket)
				}
				_ = endpoint.ServeMeshD(request, conn)
			})
		default:
			conn.Close()
		}
	}
}
