package hub

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
)

func TestStaleAdmissionConnectionErrorClassification(t *testing.T) {
	for name, err := range map[string]error{
		"eof":        io.EOF,
		"unexpected": io.ErrUnexpectedEOF,
		"reset":      syscall.ECONNRESET,
		"pipe":       syscall.EPIPE,
		"wrapped":    errors.Join(errors.New("Post"), io.EOF),
	} {
		if !staleAdmissionConnection(err) {
			t.Fatalf("%s must be retried on a fresh connection", name)
		}
	}
	for name, err := range map[string]error{
		"nil":      nil,
		"refused":  syscall.ECONNREFUSED,
		"other":    errors.New("x509: certificate signed by unknown authority"),
		"canceled": errors.New("context canceled"),
	} {
		if staleAdmissionConnection(err) {
			t.Fatalf("%s must not be retried", name)
		}
	}
}

// A pooled keep-alive connection closed by the writer side (nginx idle timeout)
// failed the first cold verification with EOF and surfaced as 502, which a
// retried call hid but a fresh chat's first heavy call did not.
func TestNodeBearerAdmissionRetriesOnceOnDeadKeepAliveConnection(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	var hits atomic.Int32
	writerHandler := writer.Handler()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nodeBearerAdmissionPath && hits.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close() // writer-side close: the client sees EOF with no response
			return
		}
		writerHandler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	member.nodeIdentity.WriterURL = proxy.URL
	claims, err := member.verifyNodeWriterBearer(httptest.NewRequest("POST", "https://member.example/mcp", nil), token)
	if err != nil || claims["client_id"] != "fixture-oauth" {
		t.Fatalf("cold verification over a dead connection failed: %v %v", claims, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("admission attempts=%d, want exactly one retry", hits.Load())
	}
}
