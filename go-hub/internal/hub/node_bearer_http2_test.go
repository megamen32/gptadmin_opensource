package hub

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

type rawConnKey struct{}

// nginx ends an idle or reloaded HTTP/2 connection with GOAWAY. A request that
// crosses it was never processed, so the reader must verify again, not answer
// 502 to a caller whose command has not even started.
func TestNodeBearerAdmissionSurvivesHTTP2GoAway(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	var hits atomic.Int32
	writerHandler := writer.Handler()
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nodeBearerAdmissionPath && hits.Add(1) == 1 {
			conn := r.Context().Value(rawConnKey{}).(net.Conn)
			goAway := []byte{0, 0, 8, 7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0} // last stream 0, NO_ERROR
			if _, err := conn.Write(goAway); err != nil {
				t.Error(err)
			}
			<-r.Context().Done()
			return
		}
		writerHandler.ServeHTTP(w, r)
	}))
	proxy.EnableHTTP2 = true
	proxy.Config.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, rawConnKey{}, conn)
	}
	proxy.StartTLS()
	defer proxy.Close()
	transport := member.nodeBearerAdmissionClient.Transport.(*http.Transport)
	transport.TLSClientConfig = proxy.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.TLSClientConfig.MinVersion = tls.VersionTLS12
	transport.ForceAttemptHTTP2 = true
	member.nodeIdentity.WriterURL = proxy.URL
	claims, err := member.verifyNodeWriterBearer(httptest.NewRequest("POST", "https://member.example/mcp", nil), token)
	if err != nil || claims["client_id"] != "fixture-oauth" {
		t.Fatalf("verification across GOAWAY failed: %v %v %v", claims, err, nodeBearerUnavailableAuditFields(err))
	}
	if hits.Load() != 2 {
		t.Fatalf("admission attempts=%d, want exactly one retry", hits.Load())
	}
}
