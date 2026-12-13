package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPollTimeoutAllowsRequestedWait(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer h.Close()
	c := New(h.URL, nil, "", "", "")
	c.HTTP.Timeout = 50 * time.Millisecond
	_, _, err := c.PollQueue(context.Background(), Beat{Name: "fixture"}, 1)
	if err != nil {
		t.Fatalf("poll client timed out before requested wait: %v", err)
	}
}
