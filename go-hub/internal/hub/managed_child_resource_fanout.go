package hub

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/megamen32/gptadmin/go-shellmcp/resourcewire"
)

type managedResourceDelivery struct {
	frame    resourcewire.Frame
	err      error
	consumed func()
}
type managedResourceGroup struct {
	cancel    context.CancelFunc
	listeners map[chan managedResourceDelivery]map[string]bool
	ack       *resourcewire.Frame
}
type managedResourceFanout struct {
	mu     sync.Mutex
	groups map[string]*managedResourceGroup
}

var resourceFanout managedResourceFanout

func (b *managedResourceFanout) subscribe(key string, start func(context.Context, func(resourcewire.Frame) error) error) (<-chan managedResourceDelivery, func()) {
	b.mu.Lock()
	if b.groups == nil {
		b.groups = make(map[string]*managedResourceGroup)
	}
	g := b.groups[key]
	created := g == nil
	var ctx context.Context
	if created {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		g = &managedResourceGroup{cancel: cancel, listeners: make(map[chan managedResourceDelivery]map[string]bool)}
		b.groups[key] = g
	}
	ch := make(chan managedResourceDelivery, 32)
	g.listeners[ch] = make(map[string]bool)
	if g.ack != nil {
		ch <- managedResourceDelivery{frame: *g.ack}
	}
	b.mu.Unlock()
	remove := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if _, ok := g.listeners[ch]; !ok {
			return
		}
		delete(g.listeners, ch)
		close(ch)
		if len(g.listeners) == 0 {
			if b.groups[key] == g {
				delete(b.groups, key)
			}
			g.cancel()
		}
	}
	if created {
		go func() {
			resourceRelayMetrics.upstream.Add(1)
			defer resourceRelayMetrics.upstream.Add(-1)
			err := start(ctx, func(frame resourcewire.Frame) error {
				b.mu.Lock()
				defer b.mu.Unlock()
				if frame.Kind == "ack" && g.ack == nil {
					copy := frame
					g.ack = &copy
				}
				uri := managedResourceCoalesceURI(frame)
				for listener, pending := range g.listeners {
					if uri != "" && pending[uri] {
						resourceRelayMetrics.coalesced.Add(1)
						continue
					}
					delivery := managedResourceDelivery{frame: frame}
					if uri != "" {
						delivery.consumed = func() { b.mu.Lock(); delete(pending, uri); b.mu.Unlock() }
					}
					select {
					case listener <- delivery:
						resourceRelayQueueWater(len(listener))
						if uri != "" {
							pending[uri] = true
						}
					default:
						resourceRelayMetrics.dropped.Add(1)
						delete(g.listeners, listener)
						close(listener)
					}
				}
				if len(g.listeners) == 0 {
					if b.groups[key] == g {
						delete(b.groups, key)
					}
					g.cancel()
				}
				return nil
			})
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.groups[key] == g {
				delete(b.groups, key)
			}
			for listener := range g.listeners {
				select {
				case listener <- managedResourceDelivery{err: err}:
				default:
				}
				close(listener)
				delete(g.listeners, listener)
			}
		}()
	}
	return ch, remove
}

func managedResourceCoalesceURI(frame resourcewire.Frame) string {
	if frame.Kind != "event" {
		return ""
	}
	var message map[string]any
	if json.Unmarshal(frame.Data, &message) != nil || firstString(message, "jsonrpc") != "2.0" || firstString(message, "method") != "notifications/resources/updated" {
		return ""
	}
	params := mapValue(message["params"])
	if !sameSubscriptionID(mapValue(params["_meta"])["io.modelcontextprotocol/subscriptionId"], frame.UpstreamID) {
		return ""
	}
	return firstString(params, "uri")
}
