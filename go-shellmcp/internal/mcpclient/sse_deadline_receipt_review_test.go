package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestReviewSSECallerDeadlineAfterAcceptedPOST(t *testing.T) {
	for _, mode := range []string{"deadline", "canceled", "independent_eof"} {
		t.Run(mode, func(t *testing.T) { reviewSSEAcceptedPOST(t, mode) })
	}
}

func reviewSSEAcceptedPOST(t *testing.T, mode string) {
	events := make(chan []byte, 4)
	var calls atomic.Int32
	accepted := make(chan struct{})
	endStream := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
			w.(http.Flusher).Flush()
			for {
				select {
				case b := <-events:
					fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
					w.(http.Flusher).Flush()
				case <-endStream:
					return
				case <-r.Context().Done():
					return
				}
			}
		}
		var req rpcRequest
		if e := json.NewDecoder(r.Body).Decode(&req); e != nil {
			t.Error(e)
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{"protocolVersion": protocolVersion}
		if req.Method == "tools/call" {
			if calls.Add(1) == 2 {
				w.WriteHeader(http.StatusAccepted)
				w.(http.Flusher).Flush()
				close(accepted)
				if mode == "independent_eof" {
					close(endStream)
				}
				return // Valid acceptance, no result arrives on the SSE stream.
			}
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "first"}}}
		}
		payload, e := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		if e != nil {
			t.Error(e)
			return
		}
		events <- payload
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	c := New()
	c.HTTP.Timeout = time.Second
	defer c.CloseAll()
	agent := supervisor.Agent{Ref: "review", Transport: "sse", URL: srv.URL, Enabled: true}
	setup, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if _, e := c.CallTool(setup, agent, "first", nil); e != nil {
		t.Fatalf("warm SSE handshake: %v", e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	if mode != "deadline" {
		cancel()
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	}
	defer cancel()
	if mode == "canceled" {
		go func() { <-accepted; cancel() }()
	}
	_, e := c.CallTool(ctx, agent, "slow", nil)
	select {
	case <-accepted:
	default:
		t.Fatal("second POST was not accepted before deadline")
	}
	switch mode {
	case "deadline":
		if !errors.Is(e, context.DeadlineExceeded) {
			t.Fatalf("want context deadline exceeded after accepted POST, got %v", e)
		}
	case "canceled":
		if !errors.Is(e, context.Canceled) {
			t.Fatalf("want context canceled after accepted POST, got %v", e)
		}
	case "independent_eof":
		if e == nil || ctx.Err() != nil || errors.Is(e, context.DeadlineExceeded) || errors.Is(e, context.Canceled) {
			t.Fatalf("want independent stream error, got %v; caller err=%v", e, ctx.Err())
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("unexpected replay: %d calls", calls.Load())
	}
}
