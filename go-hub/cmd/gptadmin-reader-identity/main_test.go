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

func TestVerifyCommandUsesTrustedTLSAndExactIssuer(t *testing.T) {
	root := t.TempDir()
	identityDir := filepath.Join(root, "identity")
	id, err := readeridentity.Prepare(identityDir, true)
	if err != nil {
		t.Fatal(err)
	}
	host := id.Label + ".t.became.bezrabotnyi.com"
	expected := "https://" + host
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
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
	var wrong atomic.Bool
	var redirect atomic.Bool
	var oversize atomic.Bool
	issuer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/oauth-authorization-server" {
			http.NotFound(w, r)
			return
		}
		if redirect.Load() {
			http.Redirect(w, r, "http://redirect.invalid/", http.StatusFound)
			return
		}
		if oversize.Load() {
			_, _ = io.WriteString(w, strings.Repeat("x", 65537))
			return
		}
		value := expected
		if wrong.Load() {
			value = "https://other.invalid"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"issuer":%q}`, value)
	}))
	issuer.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	issuer.Config.ErrorLog = log.New(io.Discard, "", 0)
	issuer.StartTLS()
	defer issuer.Close()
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
	defer proxy.Close()
	binary := filepath.Join(root, "helper")
	build := exec.Command("go", "build", "-mod=readonly", "-o", binary, ".")
	if out, e := build.CombinedOutput(); e != nil {
		t.Fatalf("helper build failed: %v: %s", e, out)
	}
	run := func(cafile string) (string, error) {
		c := exec.Command(binary, "verify", identityDir)
		c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "SSL_CERT_FILE=" + cafile, "SSL_CERT_DIR=" + empty, "HTTPS_PROXY=" + proxy.URL, "NO_PROXY="}
		out, e := c.CombinedOutput()
		if strings.Contains(string(out), id.Key) {
			t.Fatal("identity key appeared in output")
		}
		return string(out), e
	}
	if out, e := run(ca); e != nil {
		t.Fatalf("trusted matching issuer rejected: %v: %s", e, out)
	}
	wrong.Store(true)
	if _, e := run(ca); e == nil {
		t.Fatal("wrong issuer accepted")
	}
	wrong.Store(false)
	if _, e := run(filepath.Join(root, "missing-ca")); e == nil {
		t.Fatal("untrusted issuer TLS accepted")
	}
	redirect.Store(true)
	if _, e := run(ca); e == nil {
		t.Fatal("redirect accepted")
	}
	redirect.Store(false)
	oversize.Store(true)
	if _, e := run(ca); e == nil {
		t.Fatal("oversized metadata accepted")
	}
}
