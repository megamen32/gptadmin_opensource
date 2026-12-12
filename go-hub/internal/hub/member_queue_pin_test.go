package hub

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestMemberQueuePinUsesWriterPhysicalAddressOnly(t *testing.T) {
	hosts := make(chan string, 1)
	writer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts <- r.Host
		w.WriteHeader(http.StatusNoContent)
	}))
	defer writer.Close()

	endpoint, err := url.Parse(writer.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Use the fixture certificate's logical DNS host, never dial public DNS.
	cert := writer.Certificate()
	if len(cert.DNSNames) == 0 {
		t.Fatal("TLS fixture lacks logical DNS identity")
	}
	endpoint.Host = net.JoinHostPort(cert.DNSNames[0], endpoint.Port())
	origin := endpoint.String()

	reader := New(Config{ConfigDir: t.TempDir(), AuthMode: "reader",
		NodeWriterConnectTo: "127.0.0.1", DefaultTimeout: 5 * time.Second})
	defer reader.Close()
	reader.nodeIdentity = &nodeIdentity{WriterURL: origin}
	client := reader.memberQueuePeerClient(origin, true)
	if client == reader.nodePeerClient || client != reader.memberQueuePeerClient(origin, true) {
		t.Fatal("writer-specific pinned transport was not created and reused")
	}
	if reader.memberQueuePeerClient(origin, false) != reader.nodePeerClient ||
		reader.memberQueuePeerClient("https://other.invalid", true) != reader.nodePeerClient {
		t.Fatal("physical writer pin leaked to an unrelated request")
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	resp, err := client.Get(origin)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	gotHost := <-hosts
	if resp.StatusCode != http.StatusNoContent || gotHost != endpoint.Host {
		t.Fatalf("wrong physical writer or logical origin: HTTP %d, Host %q", resp.StatusCode, gotHost)
	}
}

func TestMemberFallbackPollWindows(t *testing.T) {
	for _, test := range []struct {
		timeout    time.Duration
		wantLocal  time.Duration
		wantRemote int
	}{
		{55 * time.Second, time.Second, 5},
		{2 * time.Second, time.Second, 1},
		{time.Second, 500 * time.Millisecond, 1},
	} {
		local, remote := memberFallbackPollWindows(test.timeout)
		if local != test.wantLocal || remote != test.wantRemote {
			t.Errorf("budget %v: got (%v, %d), want (%v, %d)",
				test.timeout, local, remote, test.wantLocal, test.wantRemote)
		}
	}
}
