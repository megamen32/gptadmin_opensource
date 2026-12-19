package hub

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestBezHarnessNativeAdmissionLoopback(t *testing.T) {
	driver := os.Getenv("GPTADMIN_TEST_BEZHARNESS_DRIVER")
	if driver == "" {
		t.Skip("isolated BezHarness Rust test binary not supplied")
	}
	if !filepath.IsAbs(driver) {
		t.Fatal("fixture driver path must be absolute")
	}
	for _, code := range []string{"0", "7"} {
		t.Run("exit-"+code, func(t *testing.T) {
			orderedCoordinatorQueueRetry(t, "com.gptadmin/operationID", true, true, driver, code)
		})
	}
}

type crossAdmissionFrame struct {
	ID, Sequence, Selector      string
	Completed, Refused, Dropped bool
}

type crossAdmissionWire struct {
	mu                  sync.Mutex
	active, dropNext    bool
	frames              []crossAdmissionFrame
	originalShellResult map[string]any
}

func (wire *crossAdmissionWire) wrap(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		wire.mu.Lock()
		active, drop := wire.active, wire.dropNext
		if active {
			wire.dropNext = false
		}
		wire.mu.Unlock()
		if !active {
			next(w, r)
			return
		}
		// Inspect only the synthetic operation metadata. Do not retain credentials,
		// full command arguments, or full replies.
		data, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		if err != nil {
			http.Error(w, "fixture request body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		var envelope struct {
			Params struct {
				Meta map[string]any `json:"_meta"`
			} `json:"params"`
		}
		if json.Unmarshal(data, &envelope) != nil {
			http.Error(w, "fixture frame", http.StatusBadRequest)
			return
		}
		meta := envelope.Params.Meta
		frame := crossAdmissionFrame{ID: firstString(meta, "com.gptadmin/operationID"), Sequence: firstString(meta, nativeOperationSequenceField), Selector: firstString(meta, nativeSequenceAdmissionSelectorField)}
		buffered := httptest.NewRecorder()
		next(buffered, r)
		body := buffered.Body.Bytes()
		frame.Completed = bytes.Contains(body, []byte(`"stdout":"done"`))
		frame.Refused = bytes.Contains(body, []byte(`"code":"sequence_executor_unverified"`)) && bytes.Contains(body, []byte(`"executed":false`))
		var closeDropped func() error
		if drop && frame.Completed {
			hijacker, ok := w.(http.Hijacker)
			if ok {
				socket, _, err := hijacker.Hijack()
				if err == nil {
					frame.Dropped = true
					closeDropped = socket.Close
				}
			}
		}
		wire.mu.Lock()
		wire.frames = append(wire.frames, frame)
		if frame.Dropped && frame.Completed {
			// Capture only the known synthetic command's business value. Do
			// not retain its MCP headers or a full authenticated reply.
			wire.originalShellResult = fixtureNativeBusinessResult(body)
		}
		wire.mu.Unlock()
		if closeDropped != nil {
			_ = closeDropped()
			return
		}
		for k, values := range buffered.Header() {
			for _, value := range values {
				w.Header().Add(k, value)
			}
		}
		w.WriteHeader(buffered.Code)
		_, _ = w.Write(body)
	}
}

func fixtureNativeBusinessResult(body []byte) map[string]any {
	var rpc map[string]any
	if json.Unmarshal(body, &rpc) != nil {
		for _, line := range bytes.Split(body, []byte("\n")) {
			if data, ok := bytes.CutPrefix(line, []byte("data:")); ok && json.Unmarshal(bytes.TrimSpace(data), &rpc) == nil {
				break
			}
		}
	}
	return mapValue(mapValue(mapValue(rpc["result"])["structuredContent"])["result"])
}

// A distinct loopback CA and leaf keep verification portable between the
// Go TLS client and reqwest/rustls. No private key leaves the Go fixture.
func crossAdmissionTLS(t *testing.T) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Disposable interoperability CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, BasicConstraintsValid: true, IsCA: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "Loopback interoperability fixture"},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{leafDER, caDER}, PrivateKey: leafKey}, ca
}

func runBezHarnessNativeAdmissionFixture(t *testing.T, driver, dir string, owner *Server, enrolled *nodeMember, cluster *httptest.Server, caDER []byte, caller, slug, instructions, selector, exitCode string, wire *crossAdmissionWire) {
	t.Helper()
	owner.mu.Lock()
	before := owner.taskMachineIdentityLocked("shell:mac")
	owner.mu.Unlock()
	if before == "" || instructions == "" {
		t.Fatal("fixture enrollment or authenticated context missing")
	}
	cert := filepath.Join(dir, "fixture-ca.der")
	if err := os.WriteFile(cert, caDER, 0600); err != nil {
		t.Fatal(err)
	}
	expectedPath := filepath.Join(dir, "legacy-expected.json")
	run := func(phase string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, driver, "--ignored", "--exact", "application::fleet::relay::sequence_tests::native_admission_external_loopback", "--nocapture")
		// The token and context are minted solely inside this test. Never include
		// child output in failures; require a phase-specific success marker.
		// Avoid inheriting proxy settings or unrelated credentials into the
		// disposable client. The executable path is already absolute.
		cmd.Env = []string{
			"NO_PROXY=127.0.0.1,::1",
			"BEZHARNESS_TEST_LOOPBACK_PHASE=" + phase,
			"BEZHARNESS_TEST_LOOPBACK_EXIT=" + exitCode,
			"BEZHARNESS_TEST_LOOPBACK_EXPECTED=" + expectedPath,
			"BEZHARNESS_TEST_LOOPBACK_URL=" + cluster.URL + "/server/" + slug + "/mcp",
			"BEZHARNESS_TEST_LOOPBACK_CA=" + cert,
			"BEZHARNESS_TEST_LOOPBACK_BEARER=" + caller,
			"BEZHARNESS_TEST_LOOPBACK_CONTEXT=" + instructions,
			"BEZHARNESS_TEST_LOOPBACK_PIN=" + before,
			"BEZHARNESS_TEST_LOOPBACK_SELECTOR=" + selector,
			"BEZHARNESS_TEST_LOOPBACK_LEDGER=" + filepath.Join(dir, "bezharness-client.sqlite"),
		}
		out, err := cmd.CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("loopback-client-phase-ok:"+phase)) {
			wire.mu.Lock()
			count := len(wire.frames)
			var last crossAdmissionFrame
			if count > 0 {
				last = wire.frames[count-1]
			}
			wire.mu.Unlock()
			t.Fatalf("isolated BezHarness driver did not complete %s (%v); captured=%d complete=%t refused=%t dropped=%t",
				phase, err, count, last.Completed, last.Refused, last.Dropped)
		}
	}
	wire.mu.Lock()
	wire.active = true
	wire.dropNext = true
	wire.mu.Unlock()
	run("drop")
	wire.mu.Lock()
	original := wire.originalShellResult
	wire.mu.Unlock()
	code, err := strconv.Atoi(exitCode)
	if err != nil || len(original) == 0 || firstString(original, "stdout") != "done" || intFromAny(original["returncode"]) != code || original["returncode"] == nil {
		t.Fatal("first native reply did not contain the expected synthetic business result")
	}
	// Reuse the production Code Mode shell alias normalizer, not a bespoke
	// expected response. The Rust client compares the entire returned JSON.
	want, err := json.Marshal(withShellExitFields(original))
	if err != nil {
		t.Fatal("cannot serialize expected synthetic result")
	}
	if err := os.WriteFile(expectedPath, want, 0600); err != nil {
		t.Fatal(err)
	}
	run("retry")

	replacement := shell.New(shell.Config{Name: "mac", Token: strings.Repeat("z", 32), IdentityDir: filepath.Join(dir, "cross-replacement"), DisableSelfUpdate: true})
	defer replacement.Close()
	_, identity, err := replacement.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	owner.mu.Lock()
	owner.membershipMu.Lock()
	enrolled.LocalID, enrolled.LocalFingerprint = identity["server_id"], identity["fingerprint"]
	owner.agents["shell:mac"].Meta["server_id"] = enrolled.LocalID
	owner.agents["shell:mac"].Meta["fingerprint"] = enrolled.LocalFingerprint
	owner.membershipMu.Unlock()
	after := owner.taskMachineIdentityLocked("shell:mac")
	jobs := len(owner.shellJobs)
	owner.mu.Unlock()
	if after == "" || before == after {
		t.Fatal("fixture did not replace physical enrollment")
	}
	// Authorize the new machine at the former route's normal configured pin;
	// the original immutable deployment selector must still refuse it.
	installSequenceFixturePin(owner, "shell:mac")
	run("repinned")
	wire.mu.Lock()
	frames := append([]crossAdmissionFrame(nil), wire.frames...)
	wire.mu.Unlock()
	if len(frames) != 3 || !frames[0].Completed || !frames[0].Dropped || !frames[1].Completed || !frames[2].Refused {
		t.Fatalf("expected complete/drop, complete/retry, and refusal, observed %d captured calls", len(frames))
	}
	for _, f := range frames {
		if f.ID == "" || f.ID != frames[0].ID || f.Sequence != "1" || f.Selector != selector {
			t.Fatal("client changed operation identity or selector")
		}
	}
	owner.mu.Lock()
	unchanged := len(owner.shellJobs) == jobs && len(owner.shellQueues["mac"]) == 0
	owner.mu.Unlock()
	if !unchanged {
		t.Fatal("repinned operation published queue work")
	}
	if effect, err := os.ReadFile(filepath.Join(dir, "invocations")); err != nil || string(effect) != "x" {
		t.Fatal("expected exactly one harmless native effect")
	}
}
