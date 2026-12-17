package readeridentity

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// VerifyIssuer accepts only the identity-derived HTTPS issuer with system TLS trust.
func VerifyIssuer(ctx context.Context, label string) error {
	return VerifyIssuerWithAnchor(ctx, label, nil)
}

// VerifyIssuerWithAnchor accepts only the identity-derived HTTPS issuer, trusting system roots plus the optional anchor.
func VerifyIssuerWithAnchor(ctx context.Context, label string, anchor *x509.CertPool) error {
	if len(label) != 34 || !strings.HasPrefix(label, "u-") || strings.ToLower(label) != label {
		return errors.New("invalid Reader label")
	}
	if _, err := hex.DecodeString(label[2:]); err != nil {
		return errors.New("invalid Reader label")
	}
	origin := "https://" + label + ".t.became.bezrabotnyi.com"
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{RootCAs: anchor}}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/.well-known/oauth-authorization-server", nil)
	if err != nil {
		return err
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("issuer status is not OK")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 65537))
	if err != nil || len(body) > 65536 {
		return errors.New("invalid issuer response size")
	}
	var metadata struct {
		Issuer string `json:"issuer"`
	}
	if json.Unmarshal(body, &metadata) != nil || metadata.Issuer != origin {
		return errors.New("issuer mismatch")
	}
	return nil
}
