package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestStandaloneOutputProcess(t *testing.T) {
	if url := os.Getenv("TEST_VAULT_POLL_URL"); url != "" {
		dir := os.Getenv("TEST_VAULT_ROOT")
		name := os.Getenv("TEST_OPERATION_EXECUTOR")
		if name == "" {
			name = "remote"
		}
		cfg := shell.Config{Name: name, Token: "shell", HubURL: url, IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, PollInterval: time.Second, ExecTimeout: 10, LogLimit: 128, DisableSelfUpdate: true, DefaultHome: dir, DefaultCwd: dir}
		if os.Getenv("TEST_CALL_JOURNAL") != "off" {
			cfg.CallJournal = cfg.CallJournal.WithDefaultDir(cfg.IdentityDir)
		}
		if os.Getenv("TEST_LONG_BACKOFF") != "" {
			cfg.OutboxBackoffBase = time.Minute
		}
		ex := shell.New(cfg)
		defer ex.Close()
		if err := ex.ListenAndServeContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		return
	}
	s := newSecretTestServer(t)
	s.cfg.StandaloneAutoTrust = true
	s.cfg.DefaultTimeout = 15 * time.Second
	dir := t.TempDir()
	ready := make(chan struct{}, 1)
	missingRecord := make(chan string, 1)
	rejected := make(chan int, 1)
	handler := s.Handler()
	check := func(where string, b []byte) {
		for _, part := range []string{"testViolet", "TulipQ9", "newCedar", "BirchW8"} {
			if bytes.Contains(b, []byte(part)) {
				t.Errorf("secret fragment in %s", where)
			}
		}
	}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/result") || strings.HasSuffix(r.URL.Path, "/progress") {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			check("wire", b)
			r.Body = io.NopCloser(bytes.NewReader(b))
			if strings.HasSuffix(r.URL.Path, "/result") {
				var event struct {
					ID     string
					Sealed []byte `json:"sealed_output"`
				}
				if json.Unmarshal(b, &event) != nil {
					t.Error("bad result")
					return
				}
				data, err := os.ReadFile(filepath.Join(dir, "outbox", event.ID+".json"))
				if err != nil {
					t.Error(err)
				}
				check("outbox", data)
				if len(event.Sealed) == 0 {
					t.Error("missing encrypted receipt")
					return
				}
				probe := r.Clone(r.Context())
				probe.Body = io.NopCloser(bytes.NewReader(b))
				probe.Header = http.Header{}
				denied := httptest.NewRecorder()
				handler.ServeHTTP(denied, probe)
				if denied.Code != 401 && denied.Code != 403 {
					t.Errorf("unauthenticated receipt accepted: %d", denied.Code)
				}
				event.Sealed[0] ^= 1
				corrupt, _ := json.Marshal(event)
				probe = r.Clone(r.Context())
				probe.Body = io.NopCloser(bytes.NewReader(corrupt))
				probe.ContentLength = int64(len(corrupt))
				denied = httptest.NewRecorder()
				handler.ServeHTTP(denied, probe)
				if denied.Code < 400 {
					t.Error("tampered receipt committed")
				}
				select {
				case path := <-missingRecord:
					if err := os.Rename(path, path+".unavailable"); err != nil {
						t.Error(err)
						return
					}
					probe = r.Clone(r.Context())
					probe.Body = io.NopCloser(bytes.NewReader(b))
					denied = httptest.NewRecorder()
					handler.ServeHTTP(denied, probe)
					if err := os.Rename(path+".unavailable", path); err != nil {
						t.Error(err)
						return
					}
					rejected <- denied.Code
				default:
				}
			}
		}
		handler.ServeHTTP(w, r)
		if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/queue/") {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	}))
	defer web.Close()
	proc := exec.Command(os.Args[0], "-test.run=^TestStandaloneOutputProcess$")
	proc.Env = append(os.Environ(), "TEST_VAULT_POLL_URL="+web.URL, "TEST_VAULT_ROOT="+dir)
	proc.Stderr = os.Stderr
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proc.Process.Kill(); _ = proc.Wait() }()
	select {
	case <-ready:
	case <-time.After(7 * time.Second):
		t.Fatal("no poll")
	}
	run := func(command string) map[string]any {
		code := fmt.Sprintf(`return await mcp.call("shell:remote","shell_exec",{cmd:%q});`, command)
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "exec", "arguments": map[string]any{"code": code, "timeout_ms": 15000}}})
		w := callSecretMCP(t, s, string(body))
		check("reply", w.Body.Bytes())
		var frame map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &frame)
		return mapValue(mapValue(mapValue(frame["result"])["structuredContent"])["result"])
	}
	if out := run(`printf ordinary; printf warning >&2`); out["stdout"] != "ordinary" || out["stderr"] != "warning" {
		t.Errorf("empty vault lost streams: %v", out)
	}
	ref := createReadySecretForTest(t, s, "OTHER", "testVioletTulipQ9")
	missingRecord <- s.secretStore.recordPath(ref.Ref)
	reply := make(chan map[string]any, 1)
	go func() {
		reply <- run(`printf 'safe-\164estViolet'; sleep .1; printf '\124ulipQ9'; touch started; while [ ! -f proceed ]; do sleep .02; done; printf 'warn-\156ewCedar\102irchW8' >&2; exit 7`)
	}()
	deadline := time.Now().Add(6 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	createReadySecretForTest(t, s, "LATE", "newCedarBirchW8")
	if err := os.WriteFile(filepath.Join(dir, "proceed"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	out := <-reply
	select {
	case status := <-rejected:
		if status != http.StatusServiceUnavailable {
			t.Errorf("unavailable vault: status %d", status)
		}
	default:
		t.Fatal("missing unavailable-vault probe")
	}
	if out["returncode"] != float64(7) || !strings.HasPrefix(fmt.Sprint(out["stdout"]), "safe-<secret:") || !strings.HasPrefix(fmt.Sprint(out["stderr"]), "warn-<secret:") {
		t.Error("missing masked streams or exit code")
	}
	if out := run(`printf '%0200d' 0; printf '\164estViolet\124ulipQ9'; printf intact >&2`); out["stdout"] != "<output withheld>" || out["stderr"] != "intact" || out["truncated"] != true {
		t.Error("overflow did not fail closed")
	} else if out["_spilled"] != true || taskOutputFile(out, "stdout") == "" {
		t.Error("missing protected overflow download")
	} else {
		path := taskOutputFile(out, "stdout")
		var id string
		s.mu.Lock()
		for _, job := range s.shellJobs {
			if taskOutputFile(job.Result, "stdout") == path {
				id = job.ID
			}
		}
		s.mu.Unlock()
		// ADR 0005: read the executor's protected stream through the admin API.
		read := func(stream, action, transfer string) (int, map[string]any) {
			body, _ := json.Marshal(map[string]string{"stream": stream, "action": action, "transfer_id": transfer})
			r := httptest.NewRequest("POST", "/admin/api/tasks/"+id+"/output", bytes.NewReader(body))
			r.Header.Set("Authorization", "Bearer ctl")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			var reply map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			return w.Code, mapValue(reply["transfer"])
		}
		status, begin := read("stdout", "download_begin", "")
		transfer := firstString(begin, "transfer_id")
		if status != 200 || transfer == "" {
			t.Fatalf("protected download admission: %d", status)
		}
		status, chunk := read("stdout", "download_chunk", transfer)
		data, err := base64.StdEncoding.DecodeString(firstString(chunk, "data_base64"))
		check("download", data)
		if status != 200 || err != nil || string(data) != strings.Repeat("0", 200)+"<secret:hidden>" {
			t.Errorf("masked overflow did not preserve safe prefix: %v (%d bytes)", err, len(data))
		}
		if status, _ := read("stderr", "download_chunk", transfer); status != 404 && status != 409 {
			t.Error("cross-stream read allowed")
		}
		if _, err := os.Stat(filepath.Join(s.cfg.ConfigDir, "protected-output", "streams.sqlite")); !os.IsNotExist(err) {
			t.Fatal("Hub persisted an executor-owned protected stream")
		}
	}
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(s.taskDatabasePath() + suffix)
		if suffix != "" && os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		check("Hub task database", data)
	}
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		check("executor disk", b)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
