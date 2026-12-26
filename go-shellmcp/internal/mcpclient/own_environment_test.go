package mcpclient

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

// The connector is a real child process that writes down what it was given.
func TestStdioConnectorDoesNotInheritOwnCredentials(t *testing.T) {
	t.Setenv("CTL_TOKEN", "own-control")
	t.Setenv("SHELL_TOKEN", "own-shell")
	t.Setenv("OAUTH_CLIENT_SECRET", "own-signing")
	t.Setenv("ADMIN_PASSWORD", "own-admin")
	t.Setenv("ORDINARY", "kept")
	dir := t.TempDir()
	script, seen := filepath.Join(dir, "child.sh"), filepath.Join(dir, "env")
	body := `#!/bin/sh
env > "$SEEN"
while IFS= read -r line; do
 case "$line" in
  *'"method":"initialize"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}' ;;
  *'"method":"tools/list"'*) printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}' ;;
 esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	agent := supervisor.Agent{Ref: "local", Transport: "stdio", Command: script, Enabled: true,
		Env: map[string]string{"SEEN": seen, "ADMIN_PASSWORD": "set-for-connector", "FROM_PARENT": "${CTL_TOKEN}"}}
	c := New()
	defer c.CloseAll()
	if _, err := c.ListTools(context.Background(), agent); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		name, value, _ := strings.Cut(line, "=")
		got[name] = value
	}
	for _, name := range []string{"CTL_TOKEN", "SHELL_TOKEN", "OAUTH_CLIENT_SECRET"} {
		if _, present := got[name]; present {
			t.Errorf("%s reached the connector", name)
		}
	}
	for name, want := range map[string]string{"ORDINARY": "kept", "ADMIN_PASSWORD": "set-for-connector", "FROM_PARENT": "own-control"} {
		if got[name] != want {
			t.Errorf("%s did not reach the connector as configured", name)
		}
	}
}
