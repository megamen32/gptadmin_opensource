package node

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func externalTaskFixtureConfig(base, data, registry string) shell.Config {
	return shell.Config{
		Name: "resource-node", BaseURL: base, HubURL: base, Token: "fixture-executor-test-credential-only",
		Mode: "long_poll", QueueEnabled: true, HeartbeatEnabled: true, DisableSelfUpdate: true,
		IdentityDir: filepath.Join(data, "identity"), SpillDir: filepath.Join(data, "spill"),
		OutboxDir: filepath.Join(data, "outbox"), MCPConfig: registry, QueueTimeout: 1,
		PollInterval: time.Second, HeartbeatInterval: time.Second, DefaultHome: data, DefaultCwd: data,
	}
}

func TestManagedChildTasksStandaloneExecutor(t *testing.T) {
	if os.Getenv("GPTADMIN_STANDALONE_TASK_EXECUTOR_FIXTURE") != "1" {
		return
	}
	cfg := externalTaskFixtureConfig(os.Getenv("FIXTURE_HUB"), os.Getenv("FIXTURE_DATA"), os.Getenv("FIXTURE_REGISTRY"))
	executor := shell.New(cfg)
	defer executor.Close()
	if err := executor.ListenAndServeContext(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The real Hub stays up while only the executor process is killed. The
// independently hosted synthetic modern MCP child preserves its own Task.
func runExternalTaskFixture(t *testing.T, ctx context.Context, listener net.Listener, cfg hub.Config, dir, registry string, done chan<- error) func() {
	t.Helper()
	base := fmt.Sprintf("http://%s", listener.Addr())
	probeCfg := externalTaskFixtureConfig(base, dir, registry)
	probe := shell.New(probeCfg)
	name, identity, err := probe.LocalIdentity()
	probe.Close()
	if err != nil {
		t.Fatal(err)
	}
	router := hub.New(cfg)
	if err := router.RegisterLocalExecutor(name, identity, probeCfg.Token); err != nil {
		router.Close()
		t.Fatal(err)
	}
	go func() {
		defer router.Close()
		done <- router.ServeContext(ctx, listener)
	}()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var child *exec.Cmd
	start := func() {
		child = exec.Command(binary, "-test.run=^TestManagedChildTasksStandaloneExecutor$")
		child.Env = []string{"GPTADMIN_STANDALONE_TASK_EXECUTOR_FIXTURE=1", "FIXTURE_HUB=" + base, "FIXTURE_DATA=" + dir, "FIXTURE_REGISTRY=" + registry}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
	}
	stop := func() {
		if child != nil && child.Process != nil {
			_ = child.Process.Kill()
			_ = child.Wait()
			child = nil
		}
	}
	t.Cleanup(stop)
	start()
	return func() {
		stop()
		start()
	}
}
