package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

func TestNativePackagedShellMCPWorker(t *testing.T) {
	testNativePackagedShellMCPWorker(t, false)
}

func TestNativePackagedSequencedShellMCPWorker(t *testing.T) {
	testNativePackagedShellMCPWorker(t, true)
}

func testNativePackagedShellMCPWorker(t *testing.T, sequenced bool) {
	t.Helper()
	a, b := os.Getenv("GPTADMIN_TEST_WORKER_PACKAGE_A"), os.Getenv("GPTADMIN_TEST_WORKER_PACKAGE_B")
	if a == "" || b == "" || os.Geteuid() == 0 {
		t.Skip("requires explicit test binaries and an unprivileged user systemd instance")
	}
	cli, err := filepath.Abs("../../../cli.py")
	if err != nil {
		t.Fatal(err)
	}
	driver := filepath.Join(filepath.Dir(cli), "tests/e2e/node/shellmcp_user_package_fixture.py")
	modes := []string{"update", "rollback"}
	if !sequenced && os.Getenv("GPTADMIN_RESOURCE_BENCH") == "1" {
		modes = []string{"default", "opt-in"}
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			d, err := os.MkdirTemp(fmt.Sprintf("/run/user/%d", os.Geteuid()), "gptadmin-package-accept-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(d) })
			digest := sha256.Sum256([]byte(d))
			unit := fmt.Sprintf("gptadmin-package-fixture-%x.service", digest[:12])
			control := func(args ...string) (string, error) {
				out, err := exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
				return strings.TrimSpace(string(out)), err
			}
			t.Cleanup(func() {
				_, _ = control("stop", unit)
				_, _ = control("disable", "--runtime", unit)
				_, _ = control("daemon-reload")
			})
			addr := freeFixtureAddr(t)
			op, job := strings.Repeat("b", 64), "package-original-job"
			if sequenced {
				op = fmt.Sprintf("seq1.%s.1.%s", strings.Repeat("a", 64), strings.Repeat("b", 64))
			}
			key, err := ecdh.X25519().GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			var offered atomic.Bool
			var offerAt atomic.Int64
			measureBodies := os.Getenv("GPTADMIN_BENCH_HTTP_BODIES") == "1"
			var offerDown, acceptUp, acceptDown, resultUp, resultDown atomic.Int64
			var accepting atomic.Int64
			receipts := make(chan hub.TaskResult, 4)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/durable-capability"):
					_, _ = io.WriteString(w, "{\"durable_accept\":1}")
				case strings.HasSuffix(r.URL.Path, "/accept"):
					accepting.Add(1)
					if measureBodies {
						n, err := io.Copy(io.Discard, r.Body)
						if err != nil {
							t.Error("fixture could not read accept body", err)
						}
						acceptUp.Add(n)
					}
					n, _ := io.WriteString(w, "{\"ok\":true}")
					acceptDown.Add(int64(n))
				case strings.HasSuffix(r.URL.Path, "/result"):
					var result hub.TaskResult
					var body io.Reader = r.Body
					counter := &fixtureBodyReadCounter{r: body}
					if measureBodies {
						body = counter
					}
					if err := json.NewDecoder(body).Decode(&result); err != nil {
						http.Error(w, "bad fixture receipt", 400)
						return
					}
					if measureBodies {
						if _, err := io.Copy(io.Discard, counter); err != nil {
							t.Error("fixture could not finish result body", err)
						}
						resultUp.Add(counter.n)
					}
					n, _ := io.WriteString(w, "{\"ok\":true}")
					resultDown.Add(int64(n))
					select {
					case receipts <- result:
					default:
						t.Error("unexpected receipt flood")
					}
				case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/queue/") &&
					(!sequenced || r.URL.Query().Get(operationwire.Capability) == "1" && r.URL.Query().Get("durable_accept") == "1") &&
					offered.CompareAndSwap(false, true):
					offerAt.Store(time.Now().UnixNano())
					q := hub.QueueJob{ID: job, OperationID: op, ToolName: "shell_exec", DurableOffer: true, OutputKey: key.PublicKey().Bytes(), Timeout: 60, Cwd: d,
						Cmd: "touch ready; while [ ! -e release ]; do sleep 0.05; done; printf 'x\\n' >> effect; printf 'packaged-worker\\n'; exit 7"}
					if measureBodies {
						writer := &fixtureBodyWriteCounter{w: w}
						_ = json.NewEncoder(writer).Encode(q)
						offerDown.Add(writer.n)
					} else {
						_ = json.NewEncoder(w).Encode(q)
					}
				default:
					_, _ = io.WriteString(w, "{}")
				}
			}))
			defer srv.Close()
			for _, sub := range []string{"home", "config", "install", "bin", "identity", "out", "spill"} {
				if err := os.MkdirAll(filepath.Join(d, sub), 0700); err != nil {
					t.Fatal(err)
				}
			}
			env := fmt.Sprintf("INSTALL_HUB=false\nINSTALL_SHELLMCP=true\nINSTALL_GREPMESH=false\nGPTADMIN_AUTO_UPDATE=false\nSHELLMCP_AUTO_UPDATE=0\nSHELLMCP_SELF_REPAIR_DISABLE=1\nSHELLMCP_DURABLE_LINUX_WORKER=1\nSHELLMCP_QUEUE=1\nSHELLMCP_IDENTITY_DIR=%s\nSHELLMCP_OUTBOX_DIR=%s\nSHELLMCP_SPOOL_DIR=%s\nSHELLMCP_NAME=fixture-package\nLOG_LIMIT_B=1024\nHUB_URL=%s\nSHELL_HOST=127.0.0.1\nSHELL_PORT=%s\n", filepath.Join(d, "identity"), filepath.Join(d, "out"), filepath.Join(d, "spill"), srv.URL, strings.Split(addr, ":")[1])
			if mode == "default" {
				env = strings.ReplaceAll(env, "SHELLMCP_DURABLE_LINUX_WORKER=1", "SHELLMCP_DURABLE_LINUX_WORKER=0")
			}
			if sequenced {
				env += "SHELLMCP_OPERATION_SEQUENCE_V1=1\n"
			}
			if err := os.WriteFile(filepath.Join(d, "config", "gptadmin.env"), []byte(env), 0600); err != nil {
				t.Fatal(err)
			}
			pkgA := writeFixtureShellPackage(t, filepath.Join(d, "A"), a, 12601)
			pkgB := writeFixtureShellPackage(t, filepath.Join(d, "B"), b, 12602)
			runCLI := func(action, pkg string) (string, error) {
				cmd := exec.Command("python3", "-B", driver, cli, d, unit, action, pkg)
				cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			if out, err := runCLI("install", pkgA); err != nil {
				t.Fatalf("fixture package install: %v: %s", err, out)
			}
			oldPID := waitFixturePackageProcess(t, control, unit, a, d, "12601")
			waitFixtureFile(t, filepath.Join(d, "ready"))
			if mode == "default" || mode == "opt-in" {
				daemonRSS := benchmarkFixtureProcessRSS(t, fmt.Sprint(oldPID))
				var workerRSS string
				if mode == "opt-in" {
					s := New(Config{Name: "fixture-package", IdentityDir: filepath.Join(d, "identity"), OutboxDir: filepath.Join(d, "out")})
					defer s.Close()
					plan, err := s.findBoundDetachedOperation(op, job)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _, _ = control("stop", plan.Unit) })
					out, err := control("show", plan.Unit, "-p", "MainPID", "--value")
					if err != nil {
						t.Fatal(err)
					}
					workerRSS = benchmarkFixtureProcessRSS(t, out)
				}
				readyObserved := time.Now()
				if err := os.WriteFile(filepath.Join(d, "release"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				select {
				case received := <-receipts:
					if received.ID != job || received.OperationID != op || received.Error != nil || len(received.SealedOutput) == 0 {
						t.Fatal("wrong receipt")
					}
					b, err := os.ReadFile(filepath.Join(d, "effect"))
					if err != nil || string(b) != "x\n" {
						t.Fatal("wrong effect")
					}
					start := time.Unix(0, offerAt.Load())
					t.Logf("benchmark mode=%s daemon_RSS=%q worker_RSS=%q offer_to_ready_sample=%s release_to_receipt=%s sealed_output_bytes=%d", mode, daemonRSS, workerRSS, readyObserved.Sub(start), time.Since(readyObserved), len(received.SealedOutput))
					if measureBodies {
						t.Logf("HTTP bodies mode=%s offer_response=%d accept_request=%d accept_response=%d result_request=%d result_response=%d accepts=%d", mode, offerDown.Load(), acceptUp.Load(), acceptDown.Load(), resultUp.Load(), resultDown.Load(), accepting.Load())
					}
				case <-time.After(7 * time.Second):
					t.Fatal("missing receipt")
				}
				return
			}
			s := New(Config{Name: "fixture-package", IdentityDir: filepath.Join(d, "identity"), OutboxDir: filepath.Join(d, "out")})
			defer s.Close()
			plan, err := s.findBoundDetachedOperation(op, job)
			if err != nil {
				t.Fatal("old daemon did not commit worker reservation", err)
			}
			t.Cleanup(func() { _, _ = control("stop", plan.Unit) })
			snapshot := func(name string) string {
				out, err := control("show", name, "-p", "MainPID", "-p", "ControlGroup", "-p", "InvocationID")
				if err != nil || strings.Contains(out, "MainPID=0") || !strings.Contains(out, "ControlGroup=/") {
					t.Fatalf("missing live service identity for %s: %v: %s", name, err, out)
				}
				return out
			}
			oldUnit, workerUnit := snapshot(unit), snapshot(plan.Unit)
			if fixtureProperty(oldUnit, "ControlGroup") == fixtureProperty(workerUnit, "ControlGroup") || strings.HasPrefix(fixtureProperty(workerUnit, "ControlGroup"), fixtureProperty(oldUnit, "ControlGroup")+"/") {
				t.Fatal("worker shares the daemon cgroup")
			}
			out, err := runCLI(mode, pkgB)
			wantBuild, wantBinary := "12602", b
			if mode == "rollback" {
				wantBuild, wantBinary = "12601", a
				if err == nil || !strings.Contains(out, "fixture forced rejection after candidate start") {
					t.Fatalf("rollback injection failed: %v: %s", err, out)
				}
			} else if err != nil || !strings.Contains(out, "GPTAdmin updated in-place.") {
				t.Fatalf("real package update failed: %v: %s", err, out)
			}
			newPID := waitFixturePackageProcess(t, control, unit, wantBinary, d, wantBuild)
			if newPID == oldPID {
				t.Fatalf("daemon was not replaced: old=%s new=%s", oldPID, newPID)
			}
			if snapshot(plan.Unit) != workerUnit {
				t.Fatal("worker was relaunched or moved during package replacement")
			}
			select {
			case result := <-receipts:
				t.Fatalf("receipt appeared before the in-flight command was released: %+v", result.Error)
			default:
			}
			if err := os.WriteFile(filepath.Join(d, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			var received hub.TaskResult
			select {
			case received = <-receipts:
			case <-time.After(14 * time.Second):
				t.Fatal("new daemon did not deliver original receipt")
			}
			if received.ID != job || received.OperationID != op || received.Error != nil || len(received.SealedOutput) == 0 {
				t.Fatalf("wrong original receipt identity or state: id=%s op=%s error=%v", received.ID, received.OperationID, received.Error)
			}
			priv, err := hpke.NewDHKEMPrivateKey(key)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := hpke.Open(priv, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte(job), received.SealedOutput)
			if err != nil {
				t.Fatal(err)
			}
			var result map[string]any
			if err := json.Unmarshal(raw, &result); err != nil || result["stdout"] != "packaged-worker\n" || result["returncode"] != float64(7) {
				t.Fatalf("original protected receipt mismatch: %v %+v", err, result)
			}
			effect, err := os.ReadFile(filepath.Join(d, "effect"))
			if err != nil || string(effect) != "x\n" || accepting.Load() < 2 {
				t.Fatalf("expected one effect and recovery queue acceptance: effect=%q accepts=%d err=%v", effect, accepting.Load(), err)
			}
		})
	}
}

func fixtureProperty(s, k string) string {
	for _, line := range strings.Split(s, "\n") {
		if v, ok := strings.CutPrefix(line, k+"="); ok {
			return v
		}
	}
	return ""
}

func freeFixtureAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func waitFixtureFile(t *testing.T, path string) {
	t.Helper()
	until := time.Now().Add(10 * time.Second)
	for time.Now().Before(until) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("missing fixture marker %s", path)
}

func waitFixturePackageProcess(t *testing.T, control func(...string) (string, error), unit, binary, dir, build string) string {
	t.Helper()
	want := fileFixtureHash(t, binary)
	until := time.Now().Add(10 * time.Second)
	for time.Now().Before(until) {
		pid, err := control("show", unit, "-p", "MainPID", "--value")
		if err == nil && pid != "" && pid != "0" {
			f, err := os.Open("/proc/" + pid + "/exe")
			if err == nil {
				hash := sha256.New()
				_, e := io.Copy(hash, f)
				f.Close()
				if e == nil && fmt.Sprintf("%x", hash.Sum(nil)) == fmt.Sprintf("%x", want) {
					data, e := os.ReadFile(filepath.Join(dir, "install", "gptadmin_installed_build.json"))
					var marker map[string]any
					if e == nil && json.Unmarshal(data, &marker) == nil && fmt.Sprint(marker["build_version"]) == build {
						return pid
					}
				}
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	log, _ := exec.CommandContext(ctx, "journalctl", "--user", "--since", "1 min ago", "-u", unit, "-n", "14", "--no-pager", "-o", "cat").CombinedOutput()
	t.Fatalf("no matching running package %s; fixture journal: %s", build, log)
	return ""
}

func fileFixtureHash(t *testing.T, path string) [32]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	var result [32]byte
	copy(result[:], h.Sum(nil))
	return result
}

func writeFixtureShellPackage(t *testing.T, dir, binary string, build int) string {
	t.Helper()
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	name := "gptadmin-ubuntu-x64-client.tar.gz"
	pkg := filepath.Join(dir, name)
	w, err := os.Create(pkg)
	if err != nil {
		t.Fatal(err)
	}
	z := gzip.NewWriter(w)
	tw := tar.NewWriter(z)
	if err := tw.WriteHeader(&tar.Header{Name: "bin/shellmcp", Mode: 0755, Size: info.Size()}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(tw, f); err != nil {
		t.Fatal(err)
	}
	for _, c := range []io.Closer{tw, z, w} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	archive, err := os.Stat(pkg)
	if err != nil {
		t.Fatal(err)
	}
	matrix, err := json.Marshal(map[string]any{"build_version": build, "artifacts": []any{map[string]any{"file": name, "size": archive.Size(), "sha256": fmt.Sprintf("%x", fileFixtureHash(t, pkg))}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gptadmin-release-matrix.json"), matrix, 0600); err != nil {
		t.Fatal(err)
	}
	return pkg
}

func benchmarkFixtureProcessRSS(t *testing.T, pid string) string {
	t.Helper()
	pid = strings.TrimSpace(pid)
	if pid == "" || pid == "0" {
		t.Fatal("not a live fixture pid")
	}
	data, err := os.ReadFile("/proc/" + pid + "/status")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "VmRSS:"))
		}
	}
	t.Fatal("missing VmRSS")
	return ""
}

type fixtureBodyReadCounter struct {
	r io.Reader
	n int64
}

func (c *fixtureBodyReadCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type fixtureBodyWriteCounter struct {
	w io.Writer
	n int64
}

func (c *fixtureBodyWriteCounter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
