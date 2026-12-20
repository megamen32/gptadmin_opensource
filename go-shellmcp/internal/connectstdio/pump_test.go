package connectstdio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestStdioClientKeepsStandardFrames(t *testing.T) {
	input := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":"fixture","method":"tools/call","params":{"name":"echo","arguments":{"value":"hello"},"_meta":{"progressToken":7}}}`,
		`{"jsonrpc":"2.0","id":"fixture-2","method":"tools/call","params":{"name":"echo","arguments":{"value":"again"}}}`,
		`{"jsonrpc":"2.0","id":"peer-request","result":{}}`,
	}
	var got []Frame
	ids := 0
	err := Pump(context.Background(), strings.NewReader(strings.Join(input, "\n")+"\n"), Options{MaxFrameBytes: 4096,
		NewOperationID: func() (string, error) { ids++; return fmt.Sprintf("proxy-op-%d", ids), nil },
		Send:           func(_ context.Context, f Frame) error { got = append(got, f); return nil },
	})
	if err != nil || len(got) != len(input) || ids != 2 {
		t.Fatalf("err=%v frames=%d ids=%d", err, len(got), ids)
	}
	for i, f := range got {
		if string(f.Payload) != input[i] {
			t.Fatalf("frame %d was rewritten", i)
		}
		want := ""
		if i == 3 {
			want = "proxy-op-1"
		}
		if i == 4 {
			want = "proxy-op-2"
		}
		if f.OperationID != want {
			t.Fatalf("frame %d unexpected op ID %q", i, f.OperationID)
		}
	}
}

func TestStdioUnknownStopsWithoutSendingAgain(t *testing.T) {
	unknown := errors.New("fixture: result not yet known")
	request := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo"}}`
	count := 0
	err := Pump(context.Background(), strings.NewReader(request+"\n"+request+"\n"), Options{MaxFrameBytes: 512,
		NewOperationID: func() (string, error) { return "one-op", nil },
		Send: func(_ context.Context, f Frame) error {
			count++
			if f.OperationID != "one-op" {
				t.Fatal("operation ID not carried")
			}
			return unknown
		},
	})
	if !errors.Is(err, unknown) || count != 1 {
		t.Fatalf("err=%v sends=%d", err, count)
	}
}

func TestStdioRejectsToolNotificationBeforeDelivery(t *testing.T) {
	options := Options{MaxFrameBytes: 512,
		NewOperationID: func() (string, error) { t.Fatal("allocated ID for invalid notification"); return "", nil },
		Send:           func(context.Context, Frame) error { t.Fatal("sent invalid notification"); return nil },
	}
	for _, line := range []string{
		`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"echo"}}`,
		`{"jsonrpc":"2.0","id":null,"method":"tools/call"}`,
		`{"jsonrpc":"2.0","id":false,"method":"tools/call"}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","method":"ping"}`,
	} {
		if err := Pump(context.Background(), strings.NewReader(line+"\n"), options); !errors.Is(err, ErrInvalidFrame) {
			t.Fatalf("err=%v", err)
		}
	}
}

func TestStdioFrameBoundaryAndCopies(t *testing.T) {
	req := `{"jsonrpc":"2.0","id":0,"method":"tools/call"}`
	var got json.RawMessage
	o := Options{MaxFrameBytes: len(req), NewOperationID: func() (string, error) { return "op", nil }, Send: func(_ context.Context, f Frame) error { got = f.Payload; return nil }}
	if err := Pump(context.Background(), strings.NewReader(req+"\n"), o); err != nil || string(got) != req {
		t.Fatalf("exact boundary: %v", err)
	}
	o.MaxFrameBytes--
	if err := Pump(context.Background(), strings.NewReader(req+"\n"), o); err == nil {
		t.Fatal("accepted oversized frame")
	}
}
