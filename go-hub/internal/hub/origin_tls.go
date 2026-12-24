package hub

import (
	"crypto/tls"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

// originTLSConfig ends public TLS on the Hub's own listener, beside plain HTTP.
// A tunnel in passthrough mode forwards the records without the key.
type originTLSConfig struct {
	Hosts             []string
	CertFile, KeyFile string
	// ACMETermsAccepted records the operator's own agreement with the
	// certificate authority; the Hub never agrees on their behalf.
	ACMETermsAccepted bool
	ACMEDirectory     string
}

func originTLSFromEnv(get func(string) string) (*originTLSConfig, error) {
	cfg := &originTLSConfig{
		CertFile: get("GPTADMIN_ORIGIN_TLS_CERT"), KeyFile: get("GPTADMIN_ORIGIN_TLS_KEY"),
		ACMETermsAccepted: get("GPTADMIN_ORIGIN_TLS_ACME_TERMS") == "accepted",
		ACMEDirectory:     get("GPTADMIN_ORIGIN_TLS_ACME_DIRECTORY"),
	}
	for host := range strings.SplitSeq(get("GPTADMIN_ORIGIN_TLS_HOSTS"), ",") {
		if host = strings.ToLower(strings.TrimSpace(host)); host != "" {
			cfg.Hosts = append(cfg.Hosts, host)
		}
	}
	if len(cfg.Hosts) == 0 {
		return nil, nil
	}
	files := cfg.CertFile != "" && cfg.KeyFile != ""
	switch {
	case (cfg.CertFile == "") != (cfg.KeyFile == ""):
		return nil, errors.New("GPTADMIN_ORIGIN_TLS_CERT and GPTADMIN_ORIGIN_TLS_KEY belong together")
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

// originTLSHandler serves only its own names over TLS and leaves plain requests
// alone. No proxy ends this TLS, so forwarding headers come from the client.
func originTLSHandler(hosts []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			next.ServeHTTP(w, r)
			return
		}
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

// withOriginTLS adds TLS to the Hub's only public listener, so an update or a
// rollback hands both protocols over together. A broken setting refuses TLS and
// leaves plain HTTP untouched; it never turns a TLS route into a plain one.
func (s *Server) withOriginTLS(listener net.Listener, handler http.Handler) (net.Listener, http.Handler) {
	config, err := originTLSFromEnv(os.Getenv)
	if err == nil && config == nil {
		return listener, handler
	}
	var tlsConfig *tls.Config
	if err == nil {
		tlsConfig, err = config.tlsConfig(filepath.Join(s.cfg.ConfigDir, "origin-tls"))
	}
	if err != nil {
		log.Printf("origin TLS unavailable: %v", err)
		return listener, handler
	}
	log.Printf("origin TLS ready addr=%s hosts=%s", listener.Addr(), strings.Join(config.Hosts, ","))
	return newTLSOrPlainListener(listener, tlsConfig), originTLSHandler(config.Hosts, handler)
}
