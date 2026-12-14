package server

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func TestOperationInventorySchemas(t *testing.T) {
	tools := new(Server).mcpTools()
	if len(tools) == 0 {
		t.Fatal("empty executor catalog")
	}
	if os.Getenv("PRINT_OPERATION_SCHEMAS") == "1" {
		acl := withFilesystemACL(context.Background(), &hub.FilesystemACL{})
		catalog := map[string][]map[string]any{"shell:local": tools, "shell:filesystem-acl": new(Server).mcpToolsForContext(acl)}
		if err := json.NewEncoder(os.Stdout).Encode(catalog); err != nil {
			t.Fatal(err)
		}
	}
}
