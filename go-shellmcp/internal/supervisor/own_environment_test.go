package supervisor

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestInheritedEnvironmentDropsOnlyOwnCredentials(t *testing.T) {
	parent := []string{"PATH=/bin", "CTL_TOKEN=a", "SHELL_TOKEN=b=c", "OAUTH_CLIENT_SECRET=d", "GPTADMIN_CODEX_MCP_BEARER=e", "OPENCODE_SERVER_PASSWORD=keep", "HUB_URL=http://x", "SHELL=/bin/sh", "EMPTY="}
	want := []string{"PATH=/bin", "OPENCODE_SERVER_PASSWORD=keep", "HUB_URL=http://x", "SHELL=/bin/sh", "EMPTY="}
	if got := InheritedEnvironment(parent); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if parent[1] != "CTL_TOKEN=a" {
		t.Fatal("the caller's slice was changed")
	}
}

func TestStartedConnectorDoesNotInheritOwnCredentials(t *testing.T) {
	t.Setenv("CTL_TOKEN", "own-control")
	t.Setenv("SHELL_TOKEN", "own-shell")
	t.Setenv("ORDINARY", "kept")
	dir := t.TempDir()
	out := filepath.Join(dir, "env")
	manager := New([]Agent{{Ref: "child", Enabled: true, Transport: "stdio", Command: "/bin/sh",
		Args: []string{"-c", `env > "$OUT.tmp" && mv "$OUT.tmp" "$OUT"`},
		Env:  map[string]string{"OUT": out, "SHELL_TOKEN": "set-for-child"}}})
	if err := manager.Start("child"); err != nil {
		t.Fatal(err)
	}
	var seen string
	for deadline := time.Now().Add(5 * time.Second); seen == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		data, _ := os.ReadFile(out)
		seen = string(data)
	}
	if !strings.Contains(seen, "ORDINARY=kept") || !strings.Contains(seen, "SHELL_TOKEN=set-for-child") {
		t.Fatal("the connector lost its ordinary or configured variables")
	}
	if strings.Contains(seen, "own-") {
		t.Fatal("the connector inherited this process's credentials")
	}
}
