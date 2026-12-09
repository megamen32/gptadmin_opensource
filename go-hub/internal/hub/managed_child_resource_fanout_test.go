package hub

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/resourcewire"
)

func TestManagedResourceFanoutConcurrentCancellationLeavesNoGroups(t *testing.T) {
	broker := &managedResourceFanout{}
	done := make(chan struct{})
	start := func(ctx context.Context, _ func(resourcewire.Frame) error) error {
		<-ctx.Done()
		close(done)
		return ctx.Err()
	}
	var cancels []func()
	for i := 0; i < 100; i++ {
		_, cancel := broker.subscribe("shared", start)
		cancels = append(cancels, cancel)
	}
	var group sync.WaitGroup
	for _, cancel := range cancels {
		group.Add(1)
		go func(cancel func()) { defer group.Done(); cancel() }(cancel)
	}
	group.Wait()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream survived last cancellation")
	}
	broker.mu.Lock()
	remaining := len(broker.groups)
	broker.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("leaked %d fanout groups", remaining)
	}
}

func TestManagedResourceFanoutSharesAndClosesLast(t *testing.T) {
	var calls atomic.Int32
	stopped := make(chan struct{})
	started := make(chan struct{})
	broker := &managedResourceFanout{}
	upstream := func(ctx context.Context, emit func(resourcewire.Frame) error) error {
		calls.Add(1)
		if err := emit(resourcewire.Frame{Kind: "ack", Data: []byte(`{"ok":true}`)}); err != nil {
			return err
		}
		close(started)
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}
	a, cancelA := broker.subscribe("same-owner-and-filters", upstream)
	<-started
	b, cancelB := broker.subscribe("same-owner-and-filters", upstream)
	if first := <-a; first.frame.Kind != "ack" {
		t.Fatal("first listener missing ack")
	}
	if first := <-b; first.frame.Kind != "ack" {
		t.Fatal("late listener missing ack")
	}
	if calls.Load() != 1 {
		t.Fatal("compatible listeners opened multiple upstreams")
	}
	cancelA()
	select {
	case <-stopped:
		t.Fatal("first listener closed shared upstream")
	default:
	}
	cancelB()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("last listener leaked upstream")
	}
}

func TestManagedResourceFanoutOverflowDoesNotBlockOtherListener(t *testing.T) {
	broker := &managedResourceFanout{}
	emitter := make(chan func(resourcewire.Frame) error, 1)
	start := func(ctx context.Context, emit func(resourcewire.Frame) error) error {
		emitter <- emit
		<-ctx.Done()
		return ctx.Err()
	}
	slow, cancelSlow := broker.subscribe("overflow", start)
	defer cancelSlow()
	fast, cancelFast := broker.subscribe("overflow", start)
	defer cancelFast()
	emit := <-emitter
	before := resourceRelayMetrics.dropped.Load()
	for i := 0; i < 33; i++ {
		data := fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"fixture://%d","_meta":{"io.modelcontextprotocol/subscriptionId":1}}}`, i)
		if err := emit(resourcewire.Frame{Kind: "event", UpstreamID: 1, Data: []byte(data)}); err != nil {
			t.Fatal(err)
		}
		item, ok := <-fast
		if !ok {
			t.Fatal("fast listener disconnected")
		}
		if item.consumed != nil {
			item.consumed()
		}
	}
	if resourceRelayMetrics.dropped.Load() != before+1 {
		t.Fatal("overflow was not counted")
	}
	for range slow {
	}
	if err := emit(resourcewire.Frame{Kind: "event", Data: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, ok := <-fast; !ok {
		t.Fatal("slow listener blocked healthy listener")
	}
}

func TestManagedResourceFanoutCoalescesPendingUpdates(t *testing.T) {
	broker := &managedResourceFanout{}
	emitter := make(chan func(resourcewire.Frame) error, 1)
	ch, cancel := broker.subscribe("coalescing", func(ctx context.Context, emit func(resourcewire.Frame) error) error {
		emitter <- emit
		<-ctx.Done()
		return ctx.Err()
	})
	defer cancel()
	emit := <-emitter
	frame := resourcewire.Frame{Kind: "event", UpstreamID: 1, Data: []byte(`{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"fixture://a","_meta":{"io.modelcontextprotocol/subscriptionId":1}}}`)}
	for i := 0; i < 100; i++ {
		if err := emit(frame); err != nil {
			t.Fatal(err)
		}
	}
	delivery, ok := <-ch
	if !ok || delivery.frame.Kind != "event" {
		t.Fatal("coalesced event missing")
	}
	if delivery.consumed != nil {
		delivery.consumed()
	}
	select {
	case <-ch:
		t.Fatal("duplicate updates were not coalesced")
	default:
	}
	if err := emit(frame); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-ch:
		if !ok {
			t.Fatal("listener closed after coalescing")
		}
	case <-time.After(time.Second):
		t.Fatal("fresh update dropped after consumption")
	}
}
