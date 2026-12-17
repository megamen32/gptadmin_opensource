// Package managedreader connects an opted-in Server handler to the Reader transport.
package managedreader

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/bezhook/internal/bezhook"
	"github.com/megamen32/gptadmin/bezhook/readeridentity"
	"github.com/megamen32/gptadmin/bezhook/readertransport"
)

type Config struct {
	IdentityDir   string
	PublicOrigin  string
	MCPResource   string
	NodePublicURL string
	RelayHost     string
	RelayPort     int
	TLSName       string
}

func untrustedHeaders(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		copy := r.Clone(r.Context())
		copy.Header = r.Header.Clone()
		for name := range copy.Header {
			key := strings.ToLower(name)
			if key == "forwarded" || key == "x-real-ip" || key == "cf-connecting-ip" || key == "true-client-ip" || strings.HasPrefix(key, "x-forwarded-") {
				copy.Header.Del(name)
			}
		}
		handler.ServeHTTP(w, copy)
	})
}

// Start requires an existing protected installation identity and matching issuer.
// The caller owns ctx and must call the returned stop function before closing its handler.
func Start(ctx context.Context, cfg Config, handler http.Handler) (func(), error) {
	if ctx == nil || handler == nil {
		return nil, errors.New("managed Reader requires Server context and handler")
	}
	id, err := readeridentity.Prepare(cfg.IdentityDir, false)
	if err != nil {
		return nil, errors.New("managed Reader identity unavailable")
	}
	origin := "https://" + id.Label + ".t.became.bezrabotnyi.com"
	if cfg.PublicOrigin != origin || cfg.MCPResource != origin || (cfg.NodePublicURL != "" && cfg.NodePublicURL != origin) {
		return nil, errors.New("managed Reader issuer differs from configured Server origin")
	}
	if cfg.RelayHost == "" || cfg.RelayPort < 1 || cfg.RelayPort > 65535 || cfg.TLSName == "" {
		return nil, errors.New("invalid managed Reader relay")
	}
	runCtx, cancel := context.WithCancel(ctx)
	listener, err := readertransport.Listen(runCtx, "reader-"+id.Label)
	if err != nil {
		cancel()
		return nil, err
	}
	server := &http.Server{Handler: untrustedHeaders(handler), ReadHeaderTimeout: 10 * time.Second}
	serveDone := make(chan struct{})
	go func() { defer close(serveDone); _ = server.Serve(listener) }()
	transportDone := make(chan struct{})
	go func() {
		defer close(transportDone)
		_ = bezhook.RunFanout(runCtx, bezhook.Options{ManagedReader: true, ReaderKey: id.Key, Subdomain: id.Label, TLSServerName: cfg.TLSName, Endpoints: []bezhook.Gateway{{Addr: cfg.RelayHost, Port: cfg.RelayPort}}}, func(bezhook.GatewayState) {})
	}()
	return func() { cancel(); _ = server.Close(); <-serveDone; <-transportDone }, nil
}
