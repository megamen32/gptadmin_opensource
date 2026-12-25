package hub

import (
	"errors"
	"net"
	"net/http/httptest"
	"testing"
)

func TestNodeBearerAdmissionAuditNamesClosedIngress(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() { // a gateway without a healthy backend hangs up on the client
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Read(make([]byte, 1))
			_ = conn.Close()
		}
	}()
	_, member, token, _ := bearerAdmissionNodes(t)
	member.nodeIdentity.WriterURL = "https://" + listener.Addr().String()
	_, err = member.verifyJWTForRequest(httptest.NewRequest("POST", "https://member.example/mcp", nil), token)
	fields := nodeBearerUnavailableAuditFields(err)
	cause := fields["unavailable_cause"]
	if fields["unavailable_reason"] != "transport" || (cause != "closed" && cause != "reset") {
		t.Fatalf("audit fields = %#v", fields)
	}
}

func TestNodeBearerTransportCauseNeverLeaksPeerText(t *testing.T) {
	if got := nodeBearerTransportCause(errors.New("https://private/token")); got != "other" {
		t.Fatalf("cause = %q", got)
	}
}
