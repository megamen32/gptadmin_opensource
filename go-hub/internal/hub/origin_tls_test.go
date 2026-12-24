package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOriginTLSSettingsFailClosed(t *testing.T) {
	base := map[string]string{"GPTADMIN_ORIGIN_TLS_PORT": "9443", "GPTADMIN_ORIGIN_TLS_HOSTS": "Home.example, two.example"}
	with := func(extra map[string]string) func(string) string {
		return func(key string) string {
			if value, ok := extra[key]; ok {
				return value
			}
			return base[key]
		}
	}
	files := map[string]string{"GPTADMIN_ORIGIN_TLS_CERT": "/c", "GPTADMIN_ORIGIN_TLS_KEY": "/k"}
	if config, err := originTLSFromEnv(with(files)); err != nil || config == nil || config.Port != 9443 || len(config.Hosts) != 2 || config.Hosts[0] != "home.example" {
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
		"no host":                              {"GPTADMIN_ORIGIN_TLS_HOSTS": " ,", "GPTADMIN_ORIGIN_TLS_ACME_TERMS": "accepted"},
		"bad port":                             {"GPTADMIN_ORIGIN_TLS_PORT": "x", "GPTADMIN_ORIGIN_TLS_ACME_TERMS": "accepted"},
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
		r.Host = host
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
