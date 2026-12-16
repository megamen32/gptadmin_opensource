package hub

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The Hub child is only process setup. Every operation and every receipt read
// in this file goes through the real /mcp of a real Hub process, and the
// command is run by a real ShellMCP process with its own journal on disk.
func TestOperationHubChild(t *testing.T) {
	dir := os.Getenv("TEST_OPERATION_ROOT")
	if dir == "" {
		return
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	const issuer = "https://operations.example"
	s := New(Config{ConfigDir: dir, ShellToken: "shell", StandaloneAutoTrust: true, DefaultTimeout: 15 * time.Second, PollMaxTimeout: time.Second, PublicOrigin: issuer, MCPResource: issuer + "/mcp", OAuthClientSecret: strings.Repeat("q", 32)})
	bearer, err := fixtureOAuthBearer(t, s)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("http://"+l.Addr().String(), bearer)
	t.Fatal(http.Serve(l, s.Handler()))
}

type opHub struct {
	addr, token string
	stop        func()
}

func startOpHub(t *testing.T, dir string) opHub {
	t.Helper()
	c := exec.Command(os.Args[0], "-test.run=^TestOperationHubChild$")
	c.Env = append(os.Environ(), "TEST_OPERATION_ROOT="+dir)
	if os.Getenv("TEST_OPERATION_VERBOSE") != "" {
		c.Stderr = os.Stderr
	}
	p, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if c.ProcessState == nil {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	})
	line, err := bufio.NewReader(p).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(line)
	if len(f) != 2 {
		t.Fatal("hub startup: " + line)
	}
	return opHub{addr: f[0], token: f[1], stop: func() {
		if c.ProcessState == nil {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	}}
}

func opWait(t *testing.T, what string, ready func() bool) {
	t.Helper()
	until := time.Now().Add(15 * time.Second)
	for !ready() {
		if time.Now().After(until) {
			t.Fatal("gate not reached: " + what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// opOffer is what the real executor received from a real Hub queue response.
type opOffer struct {
	ID        string
	Operation string `json:"operation_id"`
	Key       string `json:"idempotency_key"`
}

// opRoute sits between one real executor and the Hub it polls. It only
// observes queue responses, can hold a result delivery, and can send the
// executor's traffic to another Hub. It never creates a job or a result.
type opRoute struct {
	url     string
	target  atomic.Pointer[url.URL]
	polls   atomic.Int32
	offers  chan opOffer
	hold    atomic.Bool
	results chan string
	release chan struct{}
}

func observeOpQueue(t *testing.T, h opHub) *opRoute {
	t.Helper()
	u, _ := url.Parse(h.addr)
	r := &opRoute{offers: make(chan opOffer, 64), results: make(chan string, 16), release: make(chan struct{})}
	r.target.Store(u)
	p := &httputil.ReverseProxy{Rewrite: func(q *httputil.ProxyRequest) { q.SetURL(r.target.Load()) }}
	p.ModifyResponse = func(res *http.Response) error {
		if res.Request.Method != "GET" || res.Request.URL.Path != "/queue/remote" || res.StatusCode/100 != 2 {
			return nil
		}
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			return err
		}
		res.Body = io.NopCloser(bytes.NewReader(data))
		var o opOffer
		_ = json.Unmarshal(data, &o)
		if o.ID != "" {
			r.offers <- o
		}
		if res.Request.URL.Host == r.target.Load().Host {
			r.polls.Add(1)
		}
		return nil
	}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if r.hold.Load() && q.Method == "POST" && strings.HasSuffix(q.URL.Path, "/result") {
			raw, _ := io.ReadAll(q.Body)
			var out opOffer
			_ = json.Unmarshal(raw, &out)
			select {
			case r.results <- out.ID:
			default:
			}
			select {
			case <-r.release:
			case <-q.Context().Done():
				return
			}
			q.Body = io.NopCloser(bytes.NewReader(raw))
			q.ContentLength = int64(len(raw))
		}
		p.ServeHTTP(w, q)
	}))
	t.Cleanup(web.Close)
	r.url = web.URL
	return r
}

// retarget sends the executor to another Hub and returns once that Hub has
// seen the executor poll, as a moved leader address would.
func (r *opRoute) retarget(t *testing.T, addr string) {
	t.Helper()
	u, _ := url.Parse(addr)
	r.target.Store(u)
	n := r.polls.Load()
	opWait(t, "executor polls the next leader", func() bool { return r.polls.Load() > n })
}

func startOpExecutor(t *testing.T, r *opRoute, dir string) {
	t.Helper()
	c := exec.Command(os.Args[0], "-test.run=^TestStandaloneOutputProcess$")
	c.Env = append(os.Environ(), "TEST_VAULT_POLL_URL="+r.url, "TEST_VAULT_ROOT="+dir)
	if binary := os.Getenv("TEST_OPERATION_SHELLMCP"); binary != "" {
		c = exec.Command(binary)
		c.Dir = dir
		c.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "HUB_URL=" + r.url,
			"SHELL_NAME=remote", "SHELL_TOKEN=shell", "SHELL_DEFAULT_HOME=" + dir,
			"SHELL_IDENTITY_DIR=" + filepath.Join(dir, "identity"), "SHELL_SPOOL_DIR=" + filepath.Join(dir, "spill"),
			"SHELL_OUTBOX_DIR=" + filepath.Join(dir, "outbox"), "QUEUE_LONG_POLL_TIMEOUT_S=1", "POLL_INTERVAL_S=1"}
	}
	if os.Getenv("TEST_OPERATION_VERBOSE") != "" {
		c.Stderr = os.Stderr
	}
	n := r.polls.Load()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if c.ProcessState == nil {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	})
	opWait(t, "executor polls", func() bool { return r.polls.Load() > n })
}

func nextOffer(t *testing.T, r *opRoute) opOffer {
	t.Helper()
	select {
	case o := <-r.offers:
		return o
	case <-time.After(10 * time.Second):
		t.Fatal("hub never dispatched")
		return opOffer{}
	}
}

func opRPC(t *testing.T, h opHub, method string, params map[string]any) map[string]any {
	t.Helper()
	params["_meta"] = map[string]any{"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}}}
	data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", h.addr+"/mcp", bytes.NewReader(data))
	req.Close = true
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil || v["result"] == nil || mapValue(v["result"])["isError"] == true {
		t.Fatalf("%s HTTP %d: %.700s", method, res.StatusCode, raw)
	}
	return mapValue(v["result"])
}

// opStart is the product's own call: /mcp tools/call exec, mcp.tasks.start.
func opStart(t *testing.T, h opHub, cmd, key string) map[string]any {
	t.Helper()
	opts := "{}"
	if key != "" {
		opts = fmt.Sprintf(`{idempotency_key:%q}`, key)
	}
	code := fmt.Sprintf(`return await mcp.tasks.start('shell:remote','shell_exec',{cmd:%q,timeout:20},%s);`, cmd, opts)
	out := opRPC(t, h, "tools/call", map[string]any{"name": "exec", "arguments": map[string]any{"code": code}})
	task := mapValue(mapValue(out["structuredContent"])["result"])
	if firstString(task, "taskId") == "" {
		t.Fatalf("no task: %.600v", out)
	}
	return task
}

// opReceipt counts one completed receipt delivered to the client on a fresh
// connection; it never resubmits the command.
func opReceipt(t *testing.T, h opHub, task map[string]any) {
	t.Helper()
	id := firstString(task, "taskId")
	opWait(t, "receipt "+id, func() bool {
		v := opRPC(t, h, "tasks/get", map[string]any{"taskId": id})
		if v["status"] == "working" {
			return false
		}
		raw, _ := json.Marshal(v)
		if v["taskId"] != id || v["status"] != "completed" || !bytes.Contains(raw, []byte("operation-done")) {
			t.Fatalf("receipt: %.800s", raw)
		}
		return true
	})
}

func opEffects(t *testing.T, marker string) int {
	t.Helper()
	data, _ := os.ReadFile(marker)
	return bytes.Count(data, []byte("effect\n"))
}

func TestOperationHistoryAfterRestartReal(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	a := startOpHub(t, root)
	r := observeOpQueue(t, a)
	startOpExecutor(t, r, dir)
	marker := filepath.Join(dir, "effects")
	task := opStart(t, a, "echo effect >> "+marker+"; printf operation-done", "history-key")
	opReceipt(t, a, task)
	a.stop()
	restarted := startOpHub(t, root)
	restarted.token = a.token
	opReceipt(t, restarted, task)
	if opEffects(t, marker) != 1 {
		t.Fatal("receipt lookup replayed the operation")
	}
}

func TestLargeOperationReceiptReal(t *testing.T) {
	dir := t.TempDir()
	a := startOpHub(t, t.TempDir())
	r := observeOpQueue(t, a)
	startOpExecutor(t, r, dir)
	marker := filepath.Join(dir, "effects")
	cmd := "echo effect >> " + marker + "; printf 'operation-done%20000s' x"
	first := opStart(t, a, cmd, "large-result")
	one := nextOffer(t, r)
	opWait(t, "original large result", func() bool {
		v := opRPC(t, a, "tasks/get", map[string]any{"taskId": first["taskId"]})
		if v["status"] == "working" {
			return false
		}
		raw, _ := json.Marshal(v)
		if v["status"] != "completed" || !bytes.Contains(raw, []byte(`"stdoutBytes":20014`)) {
			t.Fatalf("original large result: %.400s", raw)
		}
		return true
	})
	second := opStart(t, a, cmd, "large-result")
	two := nextOffer(t, r)
	id := firstString(second, "taskId")
	opWait(t, "large result replay", func() bool {
		v := opRPC(t, a, "tasks/get", map[string]any{"taskId": id})
		if v["status"] == "working" {
			return false
		}
		raw, _ := json.Marshal(v)
		if v["taskId"] != id || !bytes.Contains(raw, []byte("operation_completed_result_unavailable")) {
			t.Fatalf("expected completed write with unavailable output: %.500s", raw)
		}
		return true
	})
	if one.Operation == "" || one.Operation != two.Operation || one.ID == two.ID || opEffects(t, marker) != 1 {
		t.Fatal("large receipt retry did not preserve a single operation and effect")
	}
}

func TestSameKeyBreakReal(t *testing.T) {
	for _, mode := range []string{"control", "default", "break", "failover", "delayed"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			dirA := t.TempDir()
			a := startOpHub(t, dirA)
			ra := observeOpQueue(t, a)
			startOpExecutor(t, ra, dir)
			key := "explicit-K"
			if mode == "default" {
				key = ""
			}
			marker, gate := filepath.Join(dir, "effects"), filepath.Join(dir, "gate")
			cmd := "while [ ! -f " + gate + " ]; do sleep 0.05; done; echo effect >> " + marker + "; printf operation-done"
			receipts, effects := 0, 0
			finish := func() {
				effects = opEffects(t, marker)
				t.Logf("effects=%d receipts=%d", effects, receipts)
				if effects != 1 {
					t.Errorf("effects on the executor disk = %d, want 1", effects)
				}
			}
			// Moment: accepted, not yet executed. The client's connection is gone from here on.
			first := opStart(t, a, cmd, key)
			o1 := nextOffer(t, ra)
			if opEffects(t, marker) != 0 {
				t.Fatal("effect before the break moment")
			}
			returned := firstString(first, "idempotency_key")
			t.Logf("leader A: client key=%q returned key=%q offer id=%s operation=%s key=%s", key, returned, o1.ID, o1.Operation, o1.Key)
			switch mode {
			case "control", "default":
				db, err := sql.Open("sqlite", "file:"+filepath.Join(dirA, "tasks_state.sqlite")+"?mode=ro")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				checkLocal := func() {
					t.Helper()
					var jobs, keys, commands int
					if err := db.QueryRow(`SELECT count(*), count(CASE WHEN instr(payload, ?) > 0 OR json_type(payload,'$.request_key') IS NOT NULL THEN 1 END), count(json_type(payload,'$.sealed_pending')) FROM task_records WHERE kind='shell' AND key=?`, returned, o1.ID).Scan(&jobs, &keys, &commands); err != nil {
						t.Fatal(err)
					}
					if jobs != 1 || keys != 0 || commands != 0 {
						t.Errorf("expected only receipt metadata: jobs=%d keys=%d commands=%d", jobs, keys, commands)
					}
				}
				checkLocal()
				_ = os.WriteFile(gate, nil, 0600)
				opReceipt(t, a, first)
				checkLocal()
				receipts++
				read := opRPC(t, a, "tasks/get", map[string]any{"taskId": firstString(first, "taskId")})
				if _, has := read["idempotency_key"]; has {
					t.Error("a read carried an operation key")
				}
			case "break":
				// Same leader, same request under the same key.
				second := opStart(t, a, cmd, key)
				o2 := nextOffer(t, ra)
				t.Logf("repeat on A: offer id=%s operation=%s key=%s", o2.ID, o2.Operation, o2.Key)
				_ = os.WriteFile(gate, nil, 0600)
				opReceipt(t, a, second)
				receipts++
				if o2.Operation != o1.Operation || o2.ID == o1.ID {
					t.Error("repeat on the same leader changed the operation or reused the dispatch")
				}
			case "failover":
				// Moment: executed, receipt not yet delivered. Leader A dies.
				ra.hold.Store(true)
				_ = os.WriteFile(gate, nil, 0600)
				select {
				case id := <-ra.results:
					if id != o1.ID {
						t.Fatalf("result for %s, want %s", id, o1.ID)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("no result at the break moment")
				}
				if opEffects(t, marker) != 1 {
					t.Fatal("effect missing at the break moment")
				}
				a.stop()
				b := startOpHub(t, t.TempDir())
				b.token = a.token
				ra.retarget(t, b.addr)
				close(ra.release)
				second := opStart(t, b, cmd, key)
				o2 := nextOffer(t, ra)
				t.Logf("leader B: offer id=%s operation=%s key=%s", o2.ID, o2.Operation, o2.Key)
				opReceipt(t, b, second)
				receipts++
				if o2.Operation != o1.Operation || o2.ID == o1.ID || key != "" && o2.Key != key {
					t.Error("leader B did not carry the same operation and key under its own dispatch")
				}
				// Leader A returns. The client's next repeat gets the outcome, never a new effect.
				a = startOpHub(t, dirA)
				a.token = b.token
				ra.retarget(t, a.addr)
				third := opStart(t, a, cmd, key)
				o3 := nextOffer(t, ra)
				opReceipt(t, a, third)
				receipts++
				if o3.Operation != o1.Operation || o3.ID == o1.ID {
					t.Error("returned leader A changed the operation or replayed its old queue")
				}
			case "delayed":
				// Leader A stays alive and its result arrives late, after B answered.
				ra.hold.Store(true)
				_ = os.WriteFile(gate, nil, 0600)
				select {
				case id := <-ra.results:
					if id != o1.ID {
						t.Fatalf("result for %s, want %s", id, o1.ID)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("no result at the break moment")
				}
				b := startOpHub(t, t.TempDir())
				b.token = a.token
				rb := observeOpQueue(t, b)
				startOpExecutor(t, rb, dir)
				second := opStart(t, b, cmd, key)
				o2 := nextOffer(t, rb)
				opReceipt(t, b, second)
				receipts++
				close(ra.release)
				opReceipt(t, a, first)
				receipts++
				if o2.Operation != o1.Operation || o2.ID == o1.ID {
					t.Error("leader B did not carry the same operation under its own dispatch")
				}
			}
			finish()
			if len(o1.Operation) != 64 {
				t.Fatal("missing executor operation ID")
			}
			files, err := filepath.Glob(filepath.Join(dir, "identity", "shellmcp-operations", "??"))
			if err != nil || len(files) != 1 {
				t.Fatalf("expected one executor journal shard: %v %v", files, err)
			}
			data, err := os.ReadFile(files[0])
			var journal struct{ Slots []struct{ Key, Job string } }
			if err != nil || json.Unmarshal(data, &journal) != nil {
				t.Fatalf("cannot read executor journal: %v", err)
			}
			var jobs []string
			for _, slot := range journal.Slots {
				if slot.Key == o1.Operation {
					jobs = append(jobs, slot.Job)
				}
			}
			if len(jobs) != 1 || jobs[0] != o1.ID {
				t.Errorf("executor journal jobs=%v, want only %s", jobs, o1.ID)
			}
			if mode != "control" && (o1.Key == "" || o1.Key != returned || key != "" && key != o1.Key) {
				t.Error("the write key was missing or changed between client, leader and executor")
			}
			if mode == "control" && (o1.Key != key || returned != key) {
				t.Error("an explicit key was not forwarded unchanged")
			}
		})
	}
}
