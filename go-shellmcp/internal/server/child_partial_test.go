package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
	"github.com/megamen32/gptadmin/go-shellmcp/partialwire"
)

func partialHub(t *testing.T, status int) (*Server, func() []partialwire.Batch) {
	var mu sync.Mutex
	var got []partialwire.Batch
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Partial partialwire.Batch `json:"partial"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got = append(got, body.Partial)
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(stub.Close)
	s := &Server{hub: &hub.Client{BaseURL: stub.URL, HTTP: stub.Client()}, cfg: Config{Name: "lab", PartialInterval: 40 * time.Millisecond, PartialBytes: 4096}}
	return s, func() []partialwire.Batch {
		mu.Lock()
		defer mu.Unlock()
		return append([]partialwire.Batch(nil), got...)
	}
}

func TestChildPartialsAreGroupedAndStopWithTheCall(t *testing.T) {
	s, got := partialHub(t, 200)
	ctx, stop := s.reportPartial(context.Background(), "job")
	for range 200 {
		mcpclient.ReportProgress(ctx, "part")
		time.Sleep(time.Millisecond)
	}
	stop()
	reports, parts := got(), 0
	for _, batch := range reports {
		parts += len(batch.Parts) + batch.Dropped
	}
	if len(reports) < 2 || len(reports) > 12 || parts < 100 {
		t.Fatalf("%d reports, %d parts", len(reports), parts)
	}
	mcpclient.ReportProgress(ctx, "late")
	time.Sleep(80 * time.Millisecond)
	if len(got()) != len(reports) {
		t.Fatal("a part arrived after the call had ended")
	}
}

func TestChildPartialsStopAtAHubThatDoesNotKnowThem(t *testing.T) {
	s, got := partialHub(t, 400)
	ctx, stop := s.reportPartial(context.Background(), "job")
	defer stop()
	for range 60 {
		mcpclient.ReportProgress(ctx, "part")
		time.Sleep(2 * time.Millisecond)
	}
	if len(got()) != 1 {
		t.Fatalf("%d reports", len(got()))
	}
}
