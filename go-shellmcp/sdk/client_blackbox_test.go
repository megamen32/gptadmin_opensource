package sdk_test

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/runtime"
	"github.com/megamen32/gptadmin/go-shellmcp/sdk"
)

func TestClientCallsEmbeddedRuntime(t *testing.T) {
	const bearer = "sdk-test-credential"
	cfg := runtime.Config{Token: bearer, Name: "sdk-test", SpillDir: t.TempDir(), DisableSelfUpdate: true}
	node := runtime.New(cfg)
	t.Cleanup(func() { _ = node.Close() })
	endpoint := httptest.NewServer(node.Handler())
	t.Cleanup(endpoint.Close)

	client, err := sdk.NewClient(sdk.ClientConfig{Endpoint: endpoint.URL + "/mcp", BearerToken: bearer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	tools, err := client.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hasSystemInfo := false
	for _, tool := range tools {
		hasSystemInfo = hasSystemInfo || tool["name"] == "system_info"
	}
	if !hasSystemInfo {
		t.Fatal("daemon did not advertise system_info")
	}
	result, err := client.CallTool(context.Background(), "system_info", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result) == 0 || result["isError"] == true {
		t.Fatal("daemon did not return a successful tool result")
	}
}
