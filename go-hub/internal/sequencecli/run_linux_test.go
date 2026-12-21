//go:build gptadmin_v06_rehearsal

package sequencecli_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	"github.com/megamen32/gptadmin/go-hub/internal/sequencecli"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// Keep the fixed trust roots private while retaining the real running image and boot ID.
func TestSequenceAuthorityLifecycle(t *testing.T) {
	if os.Getenv("SEQUENCE_FIXTURE_CHILD") != "1" {
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("unshare", "-Urm", "--propagation", "private", binary, "-test.run=^TestSequenceAuthorityLifecycle$")
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "SEQUENCE_FIXTURE_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated authority: %v: %s", err, out)
		}
		return
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(os.Mkdir("root", 0700))
	check(os.Mkdir("root/proc", 0700))
	check(syscall.Mount("/proc", "root/proc", "", syscall.MS_BIND|syscall.MS_REC, ""))
	check(syscall.Chroot("root"))
	check(os.Chdir("/"))
	for _, dir := range []string{"/etc/gptadmin/sequence-v1", "/run/gptadmin/sequence-v1", "/cfg/auth-continuity", "/tmp"} {
		check(os.MkdirAll(dir, 0700))
	}
	write := func(path string, raw []byte) { check(os.WriteFile(path, raw, 0600)) }
	document := func(path string, v any) {
		raw, err := json.Marshal(v)
		check(err)
		write(path, raw)
	}
	key := func(path string) ed25519.PublicKey {
		pub, private, err := ed25519.GenerateKey(rand.Reader)
		check(err)
		write(path, private.Seed())
		return pub
	}
	run := func(args ...string) []byte {
		t.Helper()
		file, err := os.Create("/output")
		check(err)
		previous := os.Stdout
		os.Stdout = file
		err = sequencecli.Run(args)
		os.Stdout = previous
		check(file.Close())
		if err != nil {
			t.Fatalf("%s: %v", args[0], err)
		}
		raw, err := os.ReadFile("/output")
		check(err)
		return raw
	}
	reader, err := os.Open("/proc/self/exe")
	check(err)
	image, err := os.Create("/reader")
	check(err)
	_, err = io.Copy(image, reader)
	check(err)
	check(reader.Close())
	check(image.Close())
	executor := shell.New(shell.Config{Name: "alpha", IdentityDir: "/physical", DisableSelfUpdate: true})
	_, identity, err := executor.LocalIdentity()
	check(err)
	document("/registry", map[string]any{"agents": map[string]any{"shell:alpha": map[string]any{"meta": identity}}})
	write("/cfg/auth-continuity/runtime.lock", nil)
	write("/cfg/auth-continuity/state.json", []byte(`{"generation":1,"writer_id":"alpha","digest":"fixture"}`))
	write("/cfg/tasks_state.sqlite", nil)
	host := []string{"/cfg", "/registry", "/physical/shellmcp_identity.json", "/reader"}
	var evidence struct{ LocalMachine, LocalTarget, ArtifactSHA256 string }
	check(json.Unmarshal(run(append([]string{"evidence"}, host...)...), &evidence))
	if evidence.LocalTarget != "shell:alpha" || evidence.LocalMachine == "" {
		t.Fatal("wrong executor evidence")
	}
	write("/etc/gptadmin/sequence-v1/reviewer.pub", key("/reviewer"))
	document("/binding", hub.SequenceBinding{Subject: "user", Client: "client", Connection: "grant", Target: evidence.LocalTarget, Machine: evidence.LocalMachine, Author: key("/author")})
	var binding hub.SequenceSignedBinding
	check(json.Unmarshal(run("bind", "/binding", "/author"), &binding))
	owner := hub.SequenceOwnerPath{Path: "alpha", Machine: evidence.LocalMachine, ArtifactSHA256: evidence.ArtifactSHA256}
	now := time.Now().Unix()
	manifest := hub.SequenceManifest{Domain: "qa", Generation: 1, RestoreEpoch: "fresh", IssuedAt: now, ExpiresAt: now + 600,
		Bindings: []hub.SequenceSignedBinding{binding}, Owners: []hub.SequenceOwnerEvidence{{SequenceOwnerPath: owner, Role: "current", Reachable: true, OfferEnforced: true}}}
	plan := map[string]any{"LocalRole": "current", "LocalPath": "alpha", "Verifier": key("/verifier"), "LeaseKey": key("/lease"), "MaxManifestBytes": 65536, "Manifest": manifest,
		"Inventory": map[string][]hub.SequenceOwnerPath{"current": {owner}, "promotable": {}, "rollback": {}, "recovery": {}, "offline_restore": {}}}
	document("/plan", plan)
	document("/review", plan)
	plan["LocalPath"] = "different"
	document("/different", plan)
	issue := func(request []byte, command, source string) string {
		write("/request", request)
		digest := fmt.Sprintf("%x", sha256.Sum256(request))
		for _, bad := range [][]string{{"/different", "/reviewer", digest}, {"/review", "/author", digest}, {"/review", "/reviewer", strings.Repeat("0", 64)}} {
			if sequencecli.Run([]string{"approve", "/request", bad[0], bad[1], "--approve-sha256", bad[2]}) == nil {
				t.Fatal("accepted mismatched approval")
			}
		}
		approval := run("approve", "/request", "/review", "/reviewer", "--approve-sha256", digest)
		write("/approval", approval)
		write("/invalid", make([]byte, ed25519.SignatureSize))
		if sequencecli.Run([]string{command, "/request", "/invalid", source, "/lease"}) == nil {
			t.Fatal("issued without independent approval")
		}
		write("/bundle", run(command, "/request", "/approval", source, "/lease"))
		return strings.TrimSpace(string(run("publish", "/bundle")))
	}
	args := append([]string{"collect"}, host...)
	request := run(append(args, "/plan", strconv.FormatInt(now+120, 10))...)
	signed := issue(request, "issue", "/verifier")
	cfg := hub.Config{ConfigDir: "/cfg", RegistryStateFile: "/registry", AuthMode: "reader"}
	check(hub.ProvisionStoppedSequenceDomain(cfg, signed))
	server := hub.New(cfg)
	defer server.Close()
	check(server.CheckSequenceStartup())
	// Lease issuance advances in whole Unix seconds.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	args = append([]string{"collect-renew"}, host...)
	renewal := run(append(args, strconv.FormatInt(now+240, 10))...)
	if issue(renewal, "renew", signed) != signed {
		t.Fatal("renewal changed signed manifest")
	}
	check(server.CheckSequenceStartup())
	if sequencecli.Run([]string{"publish", "/bundle"}) == nil {
		t.Fatal("renewal replay replaced the live lease")
	}
	check(os.Rename("/cfg/tasks_state.sqlite", "/cfg/previous"))
	write("/cfg/tasks_state.sqlite", nil)
	if server.CheckSequenceStartup() == nil {
		t.Fatal("replaced queue retained its grant")
	}
}
