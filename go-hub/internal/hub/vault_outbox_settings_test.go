package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVaultOutboxCapacitySettingAPI(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "fixture-control"})
	defer s.Close()
	call := func(method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/admin/api/settings", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture-control")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	if w := call(http.MethodGet, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "vault_outbox_max_events") {
		t.Fatal("audit backlog setting not discoverable")
	}
	for _, body := range []string{`{"vault_outbox_max_events":0}`, `{"vault_outbox_max_events":100001}`, `{"vault_outbox_max_events":1.5}`} {
		if w := call(http.MethodPut, body); w.Code != 400 {
			t.Fatalf("accepted invalid limit: %s", body)
		}
	}
	if w := call(http.MethodPut, `{"vault_outbox_max_events":1}`); w.Code != 200 {
		t.Fatalf("valid limit rejected: %d", w.Code)
	}
}
