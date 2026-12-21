package hub

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/sdk/operation/transport"
)

// GPTADMIN_ORIGINAL_ROUTES_FILE is a local JSON array. Never take routing
// credentials, peers or fallback origins from caller metadata or heartbeats.
type originalRouteConfig struct {
	Target                  string `json:"target"`
	Executor                string `json:"executor"`
	OfferPublicKey          string `json:"offer_public_key"`
	Peer                    string `json:"peer"`
	ProbeTimeout            string `json:"probe_timeout"`
	DeliveryTimeout         string `json:"delivery_timeout"`
	HTTPSOrigin             string `json:"https_origin"`
	ServerCertificateSHA256 string `json:"server_certificate_sha256"`
	CAFile                  string `json:"ca_file"`
	ClientCertFile          string `json:"client_cert_file"`
	ClientKeyFile           string `json:"client_key_file"`
}

func originalRoute(c originalRouteConfig, socket string) (string, *originalSender, error) {
	name, ok := strings.CutPrefix(c.Target, "shell:")
	peer, peerErr := hex.DecodeString(c.Peer)
	probe, probeErr := time.ParseDuration(c.ProbeTimeout)
	timeout, timeoutErr := time.ParseDuration(c.DeliveryTimeout)
	if !ok || name == "" || name != canonicalShellQueueName(name) || strings.ContainsAny(name, "/\\:") ||
		c.Executor == "" || !filepath.IsAbs(socket) || peerErr != nil || len(peer) != 32 || hex.EncodeToString(peer) != c.Peer ||
		probeErr != nil || timeoutErr != nil || probe <= 0 || timeout <= probe {
		return "", nil, transport.ErrRoute
	}
	recipient, err := transport.ParseRecipient(c.OfferPublicKey)
	if err != nil {
		return "", nil, transport.ErrRoute
	}
	r := transport.Route{Executor: c.Executor, Recipient: recipient, Socket: socket, Peer: c.Peer, ProbeTimeout: probe, HTTPSOrigin: c.HTTPSOrigin}
	if c.HTTPSOrigin != "" || c.ServerCertificateSHA256 != "" || c.ClientCertFile != "" || c.ClientKeyFile != "" || c.CAFile != "" {
		u, err := url.Parse(c.HTTPSOrigin)
		pin, pinErr := hex.DecodeString(c.ServerCertificateSHA256)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
			u.Fragment != "" || u.RawPath != "" || (u.Path != "" && u.Path != "/") || pinErr != nil || len(pin) != 32 ||
			!filepath.IsAbs(c.ClientCertFile) || !filepath.IsAbs(c.ClientKeyFile) || c.CAFile != "" && !filepath.IsAbs(c.CAFile) {
			return "", nil, transport.ErrRoute
		}
		copy(r.ServerCertificateSHA256[:], pin)
		if r.ServerCertificateSHA256 == [32]byte{} {
			return "", nil, transport.ErrRoute
		}
	}
	return name, &originalSender{route: r, timeout: timeout}, nil
}

func loadOriginalSenders(cfg Config) (map[string]*originalSender, error) {
	f, err := os.Open(cfg.OriginalRoutesFile)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	var entries []originalRouteConfig
	if d.Decode(&entries) != nil || d.Decode(new(any)) != io.EOF || len(entries) == 0 || !cfg.OperationSequenceV1 {
		return nil, errors.New("invalid original delivery configuration or operation sequence disabled")
	}
	senders := make(map[string]*originalSender, len(entries))
	for _, c := range entries {
		name, sender, err := originalRoute(c, cfg.MeshCoreSocket)
		if err != nil || senders[name] != nil {
			return nil, transport.ErrRoute
		}
		if c.HTTPSOrigin != "" {
			sender.route.ClientCertificate, err = tls.LoadX509KeyPair(c.ClientCertFile, c.ClientKeyFile)
			if err != nil {
				return nil, err
			}
			if c.CAFile != "" {
				pem, err := os.ReadFile(c.CAFile)
				if err != nil {
					return nil, err
				}
				sender.route.Roots = x509.NewCertPool()
				if !sender.route.Roots.AppendCertsFromPEM(pem) {
					return nil, transport.ErrRoute
				}
			}
		}
		senders[name] = sender
	}
	return senders, nil
}
