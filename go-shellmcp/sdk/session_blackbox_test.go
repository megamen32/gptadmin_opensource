package sdk_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/runtime"
	"github.com/megamen32/gptadmin/go-shellmcp/sdk"
)

func TestClientDoesNotReplayToolWhenSessionDisappears(t *testing.T) {
	var attempts atomic.Int32
	const bearer = "sdk-test-credential"
	cfg := runtime.Config{Token: bearer, Name: "sdk-test", SpillDir: t.TempDir(), DisableSelfUpdate: true}
	node := runtime.New(cfg)
	t.Cleanup(func() { _ = node.Close() })
	handler := node.Handler()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			http.NotFound(w, r)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "fixture request read failed", 500)
			return
		}
		var req struct{ Method string }
		_ = json.Unmarshal(raw, &req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "fixture-session")
		case "tools/call":
			attempts.Add(1)
			http.NotFound(w, r)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(endpoint.Close)
	client, err := sdk.NewClient(sdk.ClientConfig{Endpoint: endpoint.URL + "/mcp", BearerToken: bearer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err = client.CallTool(context.Background(), "system_info", nil); err == nil {
		t.Fatal("session loss must remain visible")
	}
	if n := attempts.Load(); n != 1 {
		t.Fatalf("tool requests=%d, want one", n)
	}
	if err = client.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = client.CallTool(context.Background(), "system_info", nil); !errors.Is(err, sdk.ErrClosed) {
		t.Fatalf("call after close error=%v", err)
	}
}
