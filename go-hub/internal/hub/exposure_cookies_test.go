package hub

import (
	"net/http/httptest"
	"testing"
)

func TestStripExposureCredentials(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Add("Cookie", "theme=dark; "+adminSessionCookieName+"=owner")
	req.Header.Add("Cookie", exposureSessionCookieName+"=viewer; lang=ru; "+adminSessionCookieName+"=duplicate")
	stripExposureCredentials(req)
	if got := req.Header.Values("Cookie"); len(got) != 1 || got[0] != "theme=dark; lang=ru" {
		t.Fatal("expected only the two application cookies")
	}
}
