//go:build gptadmin_v06_rehearsal

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	rt "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

const observePrivateIP = "GPTADMIN_TEST_PRIVATE_ORIGINAL_IP_OBSERVER"
const privateProcessMode = "GPTADMIN_TEST_PRIVATE_ORIGINAL_CHILD_MODE"

type privateConsumerProcessInput struct {
	Name, Dir, ReceiptID, Output, Dial string
	Anchor                             rt.V06RehearsalAnchor
	Envelope                           []byte
}
type privateConsumerProcessResult struct {
	ReceiptID string
	Effect    string
	Denied    bool
}

func TestPrivateOriginalConsumerProcessChild(t *testing.T) {
	mode := os.Getenv(privateProcessMode)
	if mode == "" {
		t.Skip("disposable subprocess only")
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
	if err != nil {
		t.Fatal("child fixture unreadable")
	}
	var in privateConsumerProcessInput
	if json.Unmarshal(raw, &in) != nil {
		t.Fatal("child fixture malformed")
	}
	if mode == "control" {
		host, port, parseErr := net.SplitHostPort(in.Dial)
		number, numberErr := strconv.Atoi(port)
		if parseErr != nil || numberErr != nil || host != "127.0.0.1" || number < 1 || number > 65535 {
			t.Fatal("only a disposable ipv4 loopback endpoint can be used as control")
		}
		c, e := net.DialTimeout("tcp4", in.Dial, time.Second)
		if e != nil {
			t.Fatal("local control could not connect")
		}
		c.Close()
		return
	}
	if mode != "consume" {
		t.Fatal("unknown child mode")
	}
	runtime := rt.New(rt.Config{Name: in.Name, IdentityDir: in.Dir, OutboxDir: filepath.Join(in.Dir, "outbox"), OperationSequenceV1: true, DisableSelfUpdate: true})
	defer runtime.Close()
	tool := rt.V06RehearsalTool{Tool: "fixture", Action: "create-once", Arguments: []byte(`{"marker":"present"}`), Run: func(data []byte) (any, error) {
		attempts, e := os.OpenFile(filepath.Join(in.Dir, "process-attempts"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if e != nil {
			return nil, e
		}
		if _, e = attempts.WriteString("1"); e != nil {
			attempts.Close()
			return nil, e
		}
		if e = attempts.Close(); e != nil {
			return nil, e
		}
		f, e := os.OpenFile(filepath.Join(in.Dir, "process-effect"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return nil, e
		}
		_, e = f.Write(data)
		if closeErr := f.Close(); e == nil {
			e = closeErr
		}
		return "local-effect", e
	}}
	c, err := runtime.NewV06RehearsalConsumer(in.Anchor, tool)
	if err != nil {
		t.Fatal("child did not reopen exact local authority")
	}
	// This process cannot provision a grant from its input; it only consumes
	// the addressed Rights that already exist in its protected local directory.
	r, err := c.Consume(context.Background(), in.ReceiptID, in.Envelope)
	out := privateConsumerProcessResult{Denied: err != nil}
	if err == nil {
		out.ReceiptID = r.ReceiptID
		out.Effect, _ = r.Result.(string)
	}
	raw, err = json.Marshal(out)
	if err != nil || os.WriteFile(in.Output, raw, 0600) != nil {
		t.Fatal("child could not persist its fixture receipt")
	}
}

var privateIPAttempts = regexp.MustCompile(`(?:connect|sendto|sendmsg|sendmmsg)\(.*sa_family=AF_INET6?[,}]`)

func requirePrivateProcessOffline(path string) error {
	trace, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if count := len(privateIPAttempts.FindAll(trace, -1)); count != 0 {
		return fmt.Errorf("observed %d outgoing IP attempts", count)
	}
	return nil
}

func runPrivateConsumerProcess(t *testing.T, mode string, in privateConsumerProcessInput, trace string) {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "strace", "-f", "-qq", "-s", "0", "-e", "trace=connect,sendto,sendmsg,sendmmsg", "-o", trace, bin,
		"-test.run=^TestPrivateOriginalConsumerProcessChild$", "-test.count=1")
	cmd.Env = []string{privateProcessMode + "=" + mode, "GOMAXPROCS=2"}
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		t.Fatalf("isolated child %s failed: %v", mode, err)
	}
}

func TestPrivateOriginalConsumerCrossesProcessRestartWithNoIP(t *testing.T) {
	if os.Getenv(observePrivateIP) != "1" {
		t.Skip("Linux external IP observation explicitly enabled")
	}
	if _, err := exec.LookPath("strace"); err != nil {
		t.Fatal("strace required for this acceptance")
	}
	checkPrivateOriginalConsumer(t, func(t *testing.T, cfg rt.Config, anchor rt.V06RehearsalAnchor, offer privateOriginalOffer) {
		dir := t.TempDir()
		in := privateConsumerProcessInput{Name: cfg.Name, Dir: cfg.IdentityDir, Anchor: anchor, ReceiptID: offer.ReceiptID, Envelope: offer.Envelope}
		var original privateConsumerProcessResult
		for i := 0; i < 3; i++ {
			in.Output = filepath.Join(dir, "result-"+strconv.Itoa(i))
			in.ReceiptID = offer.ReceiptID
			if i == 2 {
				in.ReceiptID = "different-receipt-id"
			}
			trace := in.Output + ".trace"
			runPrivateConsumerProcess(t, "consume", in, trace)
			if err := requirePrivateProcessOffline(trace); err != nil {
				t.Fatalf("consumer not offline: %v", err)
			}
			raw, err := os.ReadFile(in.Output)
			var got privateConsumerProcessResult
			if err != nil || json.Unmarshal(raw, &got) != nil {
				t.Fatal("missing process receipt")
			}
			if i == 2 {
				if !got.Denied || got.ReceiptID != "" || got.Effect != "" {
					t.Fatal("retry under different receipt id accepted")
				}
			} else if got.Denied || got.ReceiptID != offer.ReceiptID || got.Effect != "local-effect" {
				t.Fatal("original completion missing after process restart")
			}
			if i == 0 {
				original = got
			}
			if i == 1 && got != original {
				t.Fatal("recovered process receipt changed")
			}
		}
		attempts, e := os.ReadFile(filepath.Join(in.Dir, "process-attempts"))
		if e != nil || string(attempts) != "1" {
			t.Fatal("executor tool entered more or fewer than once")
		}
		data, e := os.ReadFile(filepath.Join(in.Dir, "process-effect"))
		if e != nil || string(data) != `{"marker":"present"}` {
			t.Fatal("exact fixture effect not found")
		}

		listener, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		defer listener.Close()
		ctrl := filepath.Join(dir, "control.trace")
		runPrivateConsumerProcess(t, "control", privateConsumerProcessInput{Dial: listener.Addr().String()}, ctrl)
		if e = requirePrivateProcessOffline(ctrl); e == nil || e.Error() != "observed 1 outgoing IP attempts" {
			t.Fatalf("ordinary loopback network operation did not fail the same offline assertion: %v", e)
		}
		if os.Getenv(observePrivateIP) == "1" && os.Getenv("GPTADMIN_TEST_PRIVATE_ORIGINAL_FAIL_ON_CONTROL") == "1" {
			// Proof that using the positive assertion on the same negative-control
			// binary/network operation is an actual nonzero go test failure.
			t.Fatal(errors.New("required negative-control failure: " + e.Error()))
		}
	})
}
