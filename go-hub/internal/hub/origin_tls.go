package hub

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

// originTLSConfig describes the listener that ends public TLS on this machine.
// A tunnel in passthrough mode forwards its records without the key.
type originTLSConfig struct {
	Port              int
	Hosts             []string
	CertFile, KeyFile string
	// ACMETermsAccepted records the operator's own agreement with the
	// certificate authority; the Hub never agrees on their behalf.
	ACMETermsAccepted bool
	ACMEDirectory     string
}

func originTLSFromEnv(get func(string) string) (*originTLSConfig, error) {
	rawPort := strings.TrimSpace(get("GPTADMIN_ORIGIN_TLS_PORT"))
	if rawPort == "" {
		return nil, nil
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("GPTADMIN_ORIGIN_TLS_PORT must be a port number")
	}
	cfg := &originTLSConfig{
		Port: port, CertFile: get("GPTADMIN_ORIGIN_TLS_CERT"), KeyFile: get("GPTADMIN_ORIGIN_TLS_KEY"),
		ACMETermsAccepted: get("GPTADMIN_ORIGIN_TLS_ACME_TERMS") == "accepted",
		ACMEDirectory:     get("GPTADMIN_ORIGIN_TLS_ACME_DIRECTORY"),
	}
	for host := range strings.SplitSeq(get("GPTADMIN_ORIGIN_TLS_HOSTS"), ",") {
		if host = strings.ToLower(strings.TrimSpace(host)); host != "" {
			cfg.Hosts = append(cfg.Hosts, host)
		}
	}
	files := cfg.CertFile != "" && cfg.KeyFile != ""
	switch {
	case (cfg.CertFile == "") != (cfg.KeyFile == ""):
		return nil, errors.New("GPTADMIN_ORIGIN_TLS_CERT and GPTADMIN_ORIGIN_TLS_KEY belong together")
	case len(cfg.Hosts) == 0:
		return nil, errors.New("GPTADMIN_ORIGIN_TLS_HOSTS must name the public host")
	case !files && !cfg.ACMETermsAccepted:
		return nil, errors.New("set a certificate and key, or GPTADMIN_ORIGIN_TLS_ACME_TERMS=accepted to request one")
	}
	return cfg, nil
}

func (c originTLSConfig) tlsConfig(cache string) (*tls.Config, error) {
	if c.CertFile != "" {
		// Read per handshake: a renewed file takes effect without a restart.
		load := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			pair, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
			return &pair, err
		}
		if _, err := load(nil); err != nil {
			return nil, err
		}
		return &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}, GetCertificate: load}, nil
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return nil, err
	}
	manager := &autocert.Manager{Prompt: autocert.AcceptTOS, Cache: autocert.DirCache(cache),
		HostPolicy: autocert.HostWhitelist(c.Hosts...)}
	if c.ACMEDirectory != "" {
		manager.Client = &acme.Client{DirectoryURL: c.ACMEDirectory}
	}
	config := manager.TLSConfig()
	config.MinVersion = tls.VersionTLS12
	return config, nil
}

// originTLSHandler serves only its own names. No proxy stands in front of this
// listener, so forwarding headers can only come from the client itself.
func originTLSHandler(hosts []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(hosts, strings.ToLower(stripPort(r.Host))) {
			writeJSON(w, http.StatusMisdirectedRequest, map[string]any{"detail": "unknown public host"})
			return
		}
		for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-Ip"} {
			r.Header.Del(name)
		}
		r.Header.Set("X-Forwarded-Proto", "https")
		next.ServeHTTP(w, r)
	})
}

// serveOriginTLS never falls back to plain HTTP. A broken setting leaves the
// passthrough address closed and every other listener untouched.
func (s *Server) serveOriginTLS(handler http.Handler) *http.Server {
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second}
	config, err := originTLSFromEnv(os.Getenv)
	if err == nil && config != nil {
		err = s.startOriginTLS(server, *config, handler)
	}
	if err != nil {
		log.Printf("origin TLS listener unavailable: %v", err)
	}
	return server
}

func (s *Server) startOriginTLS(server *http.Server, config originTLSConfig, handler http.Handler) error {
	tlsConfig, err := config.tlsConfig(filepath.Join(s.cfg.ConfigDir, "origin-tls"))
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(config.Port)))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	server.Handler, server.TLSConfig = originTLSHandler(config.Hosts, handler), tlsConfig
	go func() { _ = server.ServeTLS(listener, "", "") }()
	log.Printf("origin TLS listener ready addr=%s hosts=%s", listener.Addr(), strings.Join(config.Hosts, ","))
	return nil
}
