package server

import (
	"context"
	"net/http"
	"testing"
)

func TestLocalReceiptReachesHandlerWithoutListener(t *testing.T) {
	s := New(Config{HubURL: "http://127.0.0.1:1", Name: "fixture", Token: "fixture-token"})
	defer s.Close()
	s.SetLocalReceiptHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/queue/fixture/result" || r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Errorf("unexpected request: %s %s", r.URL.Path, r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	if err := s.hub.PostResultJSON(context.Background(), "fixture", "job", []byte(`{"id":"job"}`)); err != nil {
		t.Fatal(err)
	}
}
