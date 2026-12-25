package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/partialwire"
)

func TestManyPartsDoNotUseUpTheAnswersBudget(t *testing.T) {
	var got []partialwire.Part
	listener := progressFor(WithProgress(context.Background(), func(p partialwire.Part) { got = append(got, p) }), "tools/call")
	note := fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":%q,"progress":1,"message":%q}}`, listener.token, strings.Repeat("p", 300))
	answer := `{"jsonrpc":"2.0","id":4,"result":{"content":[]}}`
	part := func(method string, params json.RawMessage) bool { return listener.notified(method, params, nil) }

	resp := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(strings.Repeat("data: "+note+"\n\n", 5000) + "data: " + answer + "\n\n"))}
	if _, err := readRPCResponse(resp, 4, 1024, part); err != nil || len(got) != 5000 {
		t.Fatal(err, len(got))
	}
	got = nil
	reader := &io.LimitedReader{R: strings.NewReader(strings.Repeat(note+"\n", 5000) + answer + "\n")}
	session := &stdioClient{dec: json.NewDecoder(reader), responseReader: reader, responseLimit: 1024}
	if _, err := session.readReply(4, part); err != nil || len(got) != 5000 {
		t.Fatal(err, len(got))
	}
}

func TestPartsStopWhenTheyCutAProtectedValue(t *testing.T) {
	var got []string
	listener := progressFor(WithProgress(context.Background(), func(p partialwire.Part) { got = append(got, p.Message) }), "tools/call")
	for _, text := range []string{"start ", "hun", "ter", "2 end", "more"} {
		note := fmt.Sprintf(`{"progressToken":%q,"progress":1,"message":%q}`, listener.token, text)
		if !listener.notified("notifications/progress", json.RawMessage(note), func(value map[string]any) map[string]any {
			value, _ = redactRemoteOutput(value, nil, []string{"hunter2"})
			return value
		}) {
			t.Fatal("an own part must be taken, shown or not")
		}
	}
	if strings.Join(got, "") != "start hunter" {
		t.Fatalf("%q", got)
	}
}

func TestForeignPartsAreIgnoredAndTokenIsOurs(t *testing.T) {
	listener := progressFor(WithProgress(context.Background(), func(partialwire.Part) { t.Error("a foreign part was accepted") }), "tools/call")
	if listener.notified("notifications/progress", json.RawMessage(`{"progressToken":"other","progress":1}`), nil) || listener.notified("notifications/message", json.RawMessage(`{}`), nil) {
		t.Fatal("accepted")
	}
	caller := map[string]any{"name": "x", "_meta": map[string]any{"progressToken": "client", "keep": 1}}
	sent := listener.request(caller).(map[string]any)["_meta"].(map[string]any)
	if sent["progressToken"] != listener.token || sent["keep"] != 1 || caller["_meta"].(map[string]any)["progressToken"] != "client" {
		t.Fatal(sent, caller)
	}
	if progressFor(WithProgress(context.Background(), nil), "tools/list") != nil {
		t.Fatal("only tools/call has partial answers")
	}
}
