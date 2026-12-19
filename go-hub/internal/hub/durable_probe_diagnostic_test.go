package hub

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestDurableProbeLocalDiagnosticPreservesHTTP(t *testing.T) {
	s := newOrderedStandaloneHub(t, t.TempDir(), "reader")
	defer s.Close()
	valid, shared := "fixture-bound-secret", "fixture-shared-secret"
	s.cfg.ShellToken = shared
	s.localExecutorTokens = map[string]string{}
	s.localExecutorTokens["shell:diagnostic-fixture"] = valid
	req := func(token string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/queue/diagnostic-fixture/durable-capability?credential=fixture-private-query", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return r
	}
	writer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
	}))
	defer writer.Close()
	f, err := os.CreateTemp(t.TempDir(), "log")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := log.Writer()
	log.SetOutput(f)
	defer log.SetOutput(old)
	handler := s.Handler()
	check := func(h http.HandlerFunc, token string, status int, original string) {
		t.Helper()
		w := httptest.NewRecorder()
		h(w, req(token))
		if w.Code != status || strings.TrimSpace(w.Body.String()) != original {
			t.Fatalf("unexpected public response: HTTP %d %q", w.Code, w.Body.String())
		}
	}
	const denied = `{"detail":"unauthorized"}`
	const allowed = `{"durable_accept":1}`
	check(handler.ServeHTTP, valid, http.StatusOK, allowed)
	for _, token := range []string{"fixture-wrong-secret", shared, "", ""} {
		check(handler.ServeHTTP, token, http.StatusUnauthorized, denied)
	}
	// Isolate the pre-existing downstream ownership denial without inventing a
	// way to make malformed credentials pass the HTTP admission middleware.
	check(s.queue, "fixture-wrong-secret", http.StatusUnauthorized, denied)
	s.memberQuorumHubs.Set([]string{writer.URL})
	s.nodePeerClient = writer.Client()
	check(func(w http.ResponseWriter, r *http.Request) {
		s.proxyMemberRequest(w, r, writer.URL, true)
	}, valid, http.StatusUnauthorized, denied)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	logs := string(b)
	for _, want := range []string{
		"durable_queue_probe_denied stage=require_shell expected_credential=local status=401",
		"durable_queue_probe_denied stage=queue_ownership expected_credential=local status=401",
		"durable_queue_probe_denied stage=forwarded_response expected_credential=member_node status=401",
	} {
		if strings.Count(logs, want) != 1 {
			t.Errorf("want one bounded diagnostic %q", want)
		}
	}
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "durable_queue_probe_denied") && (strings.Contains(line, "fixture-") || strings.Contains(line, "Authorization")) {
			t.Error("diagnostic emitted fixture secret, identity or query data")
		}
	}
}
