package hub

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOriginTLSSettingsFailClosed(t *testing.T) {
	base := map[string]string{"GPTADMIN_ORIGIN_TLS_HOSTS": "Home.example, two.example"}
	with := func(extra map[string]string) func(string) string {
		return func(key string) string {
			if value, ok := extra[key]; ok {
				return value
			}
			return base[key]
		}
	}
	files := map[string]string{"GPTADMIN_ORIGIN_TLS_CERT": "/c", "GPTADMIN_ORIGIN_TLS_KEY": "/k"}
	if config, err := originTLSFromEnv(with(files)); err != nil || config == nil || len(config.Hosts) != 2 || config.Hosts[0] != "home.example" {
		t.Fatalf("%+v %v", config, err)
	}
	if config, err := originTLSFromEnv(func(string) string { return "" }); config != nil || err != nil {
		t.Fatalf("off by default: %+v %v", config, err)
	}
	if config, err := originTLSFromEnv(with(map[string]string{"GPTADMIN_ORIGIN_TLS_ACME_TERMS": "accepted"})); err != nil || !config.ACMETermsAccepted {
		t.Fatalf("%+v %v", config, err)
	}
	for name, extra := range map[string]map[string]string{
		"no certificate and no accepted terms": {},
		"certificate without a key":            {"GPTADMIN_ORIGIN_TLS_CERT": "/c"},
	} {
		if config, err := originTLSFromEnv(with(extra)); err == nil || config != nil {
			t.Errorf("%s: %+v", name, config)
		}
	}
}

func TestOriginTLSServesOnlyItsNamesAndDropsForwardingClaims(t *testing.T) {
	handler := originTLSHandler([]string{"home.example"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Forwarded-Host") != "" || r.Header.Get("X-Forwarded-Proto") != "https" {
			t.Errorf("client supplied forwarding headers: %v", r.Header)
		}
	}))
	for host, want := range map[string]int{"home.example": 200, "HOME.example:443": 200, "other.example": 421, "localhost": 421} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host, r.TLS = host, &tls.ConnectionState{}
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		r.Header.Set("X-Forwarded-Host", "localhost")
		r.Header.Set("X-Forwarded-Proto", "http")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s: %d", host, w.Code)
		}
	}
}

func originTLSFixture(t *testing.T) *tls.Config {
	t.Helper()
	source := httptest.NewUnstartedServer(nil)
	source.StartTLS()
	defer source.Close()
	dir := t.TempDir()
	pair := source.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, block := range map[string]*pem.Block{"crt": {Type: "CERTIFICATE", Bytes: pair.Certificate[0]}, "key": {Type: "PRIVATE KEY", Bytes: key}} {
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	roots := x509.NewCertPool()
	roots.AddCert(source.Certificate())
	t.Setenv("GPTADMIN_ORIGIN_TLS_HOSTS", "example.com")
	t.Setenv("GPTADMIN_ORIGIN_TLS_CERT", filepath.Join(dir, "crt"))
	t.Setenv("GPTADMIN_ORIGIN_TLS_KEY", filepath.Join(dir, "key"))
	return &tls.Config{RootCAs: roots, ServerName: "example.com"}
}

func originTLSClient(address string, config *tls.Config) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: config, ForceAttemptHTTP2: true, DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}}}
}

func readyOver(client *http.Client, url string) (string, error) {
	reply, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer reply.Body.Close()
	_, err = io.Copy(io.Discard, reply.Body)
	return reply.Proto + " " + reply.Status, err
}

// An update stops the old process before it starts the new one. The inherited
// socket keeps public TLS connections waiting in between, as it does for HTTP.
func TestOriginTLSWaitsForTheSuccessorOnTheInheritedSocket(t *testing.T) {
	config := originTLSFixture(t)
	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	inherited, err := first.(*net.TCPListener).File() // systemd's own descriptor
	if err != nil {
		t.Fatal(err)
	}
	defer inherited.Close()
	address := first.Addr().String()
	serve := func(listener net.Listener) func() {
		hub := New(Config{ConfigDir: t.TempDir(), OutputDir: t.TempDir(), CtlToken: "fixture-only"})
		ctx, stop := context.WithCancel(context.Background())
		stopped := make(chan error, 1)
		go func() { stopped <- hub.ServeContext(ctx, hub.EnableNodeHandoff(listener)) }()
		return func() {
			stop()
			if err := <-stopped; err != nil {
				t.Errorf("stop: %v", err)
			}
		}
	}
	secure, plain := originTLSClient(address, config), originTLSClient(address, nil)
	stopFirst := serve(first)
	if got, err := readyOver(secure, "https://example.com/livez"); got != "HTTP/2.0 200 OK" {
		t.Fatalf("TLS: %s %v", got, err)
	}
	if got, err := readyOver(plain, "http://"+address+"/livez"); got != "HTTP/1.1 200 OK" {
		t.Fatalf("plain HTTP: %s %v", got, err)
	}
	stopFirst()

	type result struct {
		got string
		err error
	}
	waiting := make(chan result, 1)
	go func() {
		got, err := readyOver(secure, "https://example.com/livez")
		waiting <- result{got, err}
	}()
	select {
	case early := <-waiting:
		t.Fatalf("not held during the replacement: %+v", early)
	case <-time.After(300 * time.Millisecond):
	}
	second, err := net.FileListener(inherited)
	if err != nil {
		t.Fatal(err)
	}
	defer serve(second)()
	if held := <-waiting; held.got != "HTTP/2.0 200 OK" {
		t.Fatalf("the held connection was lost: %+v", held)
	}
}

func TestTLSOrPlainListenerDeliversAcceptedConnectionsAfterClose(t *testing.T) {
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := newTLSOrPlainListener(base, &tls.Config{})
	dial := func() net.Conn {
		conn, err := net.Dial("tcp", base.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	waiting := func() int {
		listener.mu.Lock()
		defer listener.mu.Unlock()
		return len(listener.waiting)
	}
	silent, speaking := dial(), dial()
	for deadline := time.Now().Add(5 * time.Second); waiting() != 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("connections were not accepted")
		}
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := speaking.Write([]byte("GET")); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 3)
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "GET" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := listener.Accept(); err == nil {
		t.Fatal("a closed listener still accepts")
	}
	if _, err := silent.Read(got); err != io.EOF {
		t.Fatalf("silent connection: %v", err)
	}
}
