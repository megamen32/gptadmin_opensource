package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConsoleLogRedactionAndParsing(t *testing.T) {
	raw := []byte("{\"MESSAGE\":\"Bearer top-secret token=abc password=foo api_key:bar https://example.test/?token=secret123\",\"PRIORITY\":\"4\",\"__REALTIME_TIMESTAMP\":\"1793450000000000\"}\n" +
		"{\"MESSAGE\":\"ordinary event\",\"PRIORITY\":\"6\",\"__REALTIME_TIMESTAMP\":\"1793450000000001\"}\n")
	entries, partial := parseConsoleEntries(raw, "gptadmin-node@node-44.service")
	if partial || len(entries) != 2 || entries[0].Unit != "gptadmin-node@node-44.service" {
		t.Fatal("incorrect source or coverage")
	}
	if len(entries) != 2 || entries[0].Level != "warn" || entries[1].Level != "info" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	for _, secret := range []string{"top-secret", "abc", "foo", "bar", "secret123"} {
		if strings.Contains(entries[0].Message, secret) {
			t.Fatalf("console leaked %q: %s", secret, entries[0].Message)
		}
	}
	if entries[1].Message != "ordinary event" || entries[0].Time == "" {
		t.Fatalf("ordinary console fields lost: %+v", entries)
	}
}

func TestConsoleRequiresCtlAndRejectsInvalidRequests(t *testing.T) {
	s := New(Config{CtlToken: "private-test-token", ConfigDir: t.TempDir()})
	defer s.Close()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api/console", nil))
	if w.Code < 400 {
		t.Fatalf("unprivileged console access succeeded: %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.adminConsole(w, httptest.NewRequest(http.MethodGet, "/admin/api/console?limit=10000", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("limit should be checked before journal execution: %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.adminConsole(w, httptest.NewRequest(http.MethodPost, "/admin/api/console", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("console must be read-only: %d", w.Code)
	}
}

func TestResolveHubJournalSource(t *testing.T) {
	env := map[string]string{"INVOCATION_ID": "test", "GPTADMIN_LOG_NAMESPACE": " application "}
	getenv := func(k string) string { return env[k] }
	source := resolveHubJournalSource(getenv, "0::/system.slice/gptadmin-node@node-44.service")
	if !source.Available || source.Unit != "gptadmin-node@node-44.service" || source.Namespace != "application" {
		t.Fatalf("unexpected source: %+v", source)
	}
	if got := strings.Join(source.journalArgs("500"), " "); !strings.Contains(got, "--namespace=application") || !strings.Contains(got, "--unit=gptadmin-node@node-44.service") {
		t.Fatalf("incorrect journal arguments: %q", got)
	}
	env["GPTADMIN_LOG_NAMESPACE"] = ""
	if source := resolveHubJournalSource(getenv, "0::/system.slice/gptadmin-hub.service"); !source.Available || source.Namespace != "" {
		t.Fatalf("unexpected legacy source: %+v", source)
	}
	if source := resolveHubJournalSource(getenv, "0::/system.slice/other.service"); source.Available {
		t.Fatal("other services must not be exposed in the application console")
	}
	delete(env, "INVOCATION_ID")
	if source := resolveHubJournalSource(getenv, "0::/system.slice/gptadmin-hub.service"); source.Available {
		t.Fatal("non-systemd process must not report journal availability")
	}
}
