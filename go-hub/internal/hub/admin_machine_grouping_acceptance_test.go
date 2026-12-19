package hub

import (
	"path/filepath"
	"strings"
	"testing"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// Start two real executor runtimes with independent persistent identities on
// this test host and use the authenticated Machines HTTP projection. A hostname
// is an observation, not the proof that these installations share a host.
func TestAdminMachineMultipleInstallationsAcrossHostnameRename(t *testing.T) {
	if localPhysicalMachineID() == "" {
		t.Skip("operating system does not expose a physical grouping observation")
	}
	root := t.TempDir()
	hub := New(Config{CtlToken: "compact-admin", ConfigDir: filepath.Join(root, "hub")})
	defer hub.Close()
	type identities struct {
		machine   [2]string
		physical  [2]string
		instances [2]string
	}
	run := func(hostname string) identities {
		t.Helper()
		var result identities
		var routes [2]string
		for i, instance := range []string{"acceptance-shell", "acceptance-full"} {
			path := filepath.Join(root, instance)
			cfg := shell.Config{Name: instance, IdentityDir: filepath.Join(path, "identity"), SpillDir: filepath.Join(path, "spill"), OutboxDir: filepath.Join(path, "outbox")}
			executor := shell.New(cfg)
			defer executor.Close()
			name, pin, err := executor.LocalIdentity()
			if err != nil {
				t.Fatal(err)
			}
			result.instances[i] = pin["server_id"]
			if err := hub.RegisterLocalExecutor(name, pin, strings.Repeat(string(rune('a'+i)), 32)); err != nil {
				t.Fatal(err)
			}
			routes[i] = "shell:" + name
			// Model only the observation change. Identity and enrollment are
			// produced by the real runtimes, not synthesized from this string.
			hub.mu.Lock()
			hub.agents[routes[i]].Meta["hostname"] = hostname
			hub.mu.Unlock()
		}
		view := adminMachinesHTTP(t, hub)
		for i, route := range routes {
			row := machineByTarget(t, view, route)
			result.machine[i] = firstString(row, "machine_id")
			result.physical[i] = firstString(row, "physical_machine_id")
			if result.machine[i] == "" || firstString(row, "hostname") != hostname {
				t.Fatalf("missing ID or hostname observation for %s", route)
			}
		}
		return result
	}
	before := run("host-before")
	after := run("host-after")
	if before.instances[0] == before.instances[1] || before.instances != after.instances {
		t.Fatalf("independent installation identities were missing or changed across restart: %v -> %v", before.instances, after.instances)
	}
	if before.machine != after.machine {
		t.Errorf("hostname change disrupted machine identity: %v -> %v", before.machine, after.machine)
	}
	if after.machine[0] == after.machine[1] {
		t.Fatal("presentation must not merge canonical task and routing identities")
	}
	if before.physical != after.physical || after.physical[0] == "" || after.physical[0] != after.physical[1] {
		t.Errorf("same physical machine split into %d inventory rows for two independent installations; want one machine with separate instance IDs", 2)
	}
}

func TestAdminMachineIgnoresClaimedPhysicalIdentity(t *testing.T) {
	hub := New(Config{CtlToken: "compact-admin", ConfigDir: t.TempDir()})
	defer hub.Close()
	for i, route := range []string{"shell:remote-one", "shell:remote-two"} {
		id := strings.Repeat(string(rune('a'+i)), 16)
		seedMachineAgent(hub, route, id, id, nowFloat(), true)
		hub.agents[route].Meta["physical_machine_id"] = "p" + strings.Repeat("a", 64)
		hub.agents[route].Meta["local_executor"] = true
	}
	out := adminMachinesHTTP(t, hub)
	one := machineByTarget(t, out, "shell:remote-one")
	two := machineByTarget(t, out, "shell:remote-two")
	if one["machine_id"] == two["machine_id"] || one["physical_machine_id"] != nil || two["physical_machine_id"] != nil {
		t.Fatalf("unproven remote claims changed the inventory: %v %v", one, two)
	}
}
