package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/bezhook/readeridentity"
)

func selfSignedCert(t *testing.T, host string) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key
}

type issuerFixture struct {
	root, identityDir, host, expected, ca, empty, binary, proxyURL, key string
	wrong, redirect, oversize                                           atomic.Bool
}

func startIssuer(t *testing.T) *issuerFixture {
	t.Helper()
	root := t.TempDir()
	identityDir := filepath.Join(root, "identity")
	id, err := readeridentity.Prepare(identityDir, true)
	if err != nil {
		t.Fatal(err)
	}
	host := id.Label + ".t.became.bezrabotnyi.com"
	expected := "https://" + host
	certPEM, key := selfSignedCert(t, host)
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(root, "ca.pem")
	if err = os.WriteFile(ca, certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(root, "empty")
	if err = os.Mkdir(empty, 0700); err != nil {
		t.Fatal(err)
	}
	f := &issuerFixture{root: root, identityDir: identityDir, host: host, expected: expected, ca: ca, empty: empty, key: id.Key}
	issuer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/oauth-authorization-server" {
			http.NotFound(w, r)
			return
		}
		if f.redirect.Load() {
			http.Redirect(w, r, "http://redirect.invalid/", http.StatusFound)
			return
		}
		if f.oversize.Load() {
			_, _ = io.WriteString(w, strings.Repeat("x", 65537))
			return
		}
		value := expected
		if f.wrong.Load() {
			value = "https://other.invalid"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"issuer":%q}`, value)
	}))
	issuer.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	issuer.Config.ErrorLog = log.New(io.Discard, "", 0)
	issuer.StartTLS()
	t.Cleanup(issuer.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != host+":443" {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		upstream, e := net.Dial("tcp", issuer.Listener.Addr().String())
		if e != nil {
			return
		}
		conn, _, e := w.(http.Hijacker).Hijack()
		if e != nil {
			upstream.Close()
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() { _, _ = io.Copy(upstream, conn); _ = upstream.Close() }()
		_, _ = io.Copy(conn, upstream)
		_ = conn.Close()
	}))
	t.Cleanup(proxy.Close)
	f.proxyURL = proxy.URL
	binary := filepath.Join(root, "helper")
	build := exec.Command("go", "build", "-mod=readonly", "-o", binary, ".")
	if out, e := build.CombinedOutput(); e != nil {
		t.Fatalf("helper build failed: %v: %s", e, out)
	}
	f.binary = binary
	return f
}

func (f *issuerFixture) run(t *testing.T, args ...string) (string, error) {
	c := exec.Command(f.binary, args...)
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.root, "SSL_CERT_FILE=" + filepath.Join(f.root, "missing-ca"), "SSL_CERT_DIR=" + f.empty, "HTTPS_PROXY=" + f.proxyURL, "NO_PROXY="}
	out, e := c.CombinedOutput()
	if strings.Contains(string(out), f.key) {
		t.Fatal("identity key appeared in output")
	}
	return string(out), e
}

func TestVerifyCommandUsesTrustedTLSAndExactIssuer(t *testing.T) {
	f := startIssuer(t)
	run := func(cafile string) (string, error) {
		args := []string{"verify", f.identityDir}
		if cafile != "" {
			args = append(args, "--ca-file", cafile)
		}
		return f.run(t, args...)
	}
	if out, e := run(f.ca); e != nil {
		t.Fatalf("trusted matching issuer rejected: %v: %s", e, out)
	}
	f.wrong.Store(true)
	if _, e := run(f.ca); e == nil {
		t.Fatal("wrong issuer accepted")
	}
	f.wrong.Store(false)
	if _, e := run(""); e == nil {
		t.Fatal("untrusted issuer TLS accepted")
	}
	f.redirect.Store(true)
	if _, e := run(f.ca); e == nil {
		t.Fatal("redirect accepted")
	}
	f.redirect.Store(false)
	f.oversize.Store(true)
	if _, e := run(f.ca); e == nil {
		t.Fatal("oversized metadata accepted")
	}
}

func TestVerifyCommandHonoursExplicitAnchor(t *testing.T) {
	f := startIssuer(t)
	decoyPEM, _ := selfSignedCert(t, f.host)
	decoy := filepath.Join(f.root, "other-ca.pem")
	if err := os.WriteFile(decoy, decoyPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if out, e := f.run(t, "verify", f.identityDir, "--ca-file", f.ca); e != nil || !strings.Contains(out, "Reader issuer verified") {
		t.Fatalf("explicit anchor rejected: %v: %s", e, out)
	}
	if _, e := f.run(t, "verify", f.identityDir); e == nil {
		t.Fatal("untrusted issuer accepted without anchor")
	}
	if _, e := f.run(t, "verify", f.identityDir, "--ca-file", decoy); e == nil {
		t.Fatal("wrong anchor accepted")
	}
}
