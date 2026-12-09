package hub

import "sync/atomic"

var resourceRelayMetrics struct {
	upstream, downstream                                               atomic.Int64
	reconnect, coalesced, dropped, authClosed, acknowledged, ackMillis atomic.Uint64
	queueHighWater                                                     atomic.Uint64
}

func resourceRelayMetricsSnapshot() map[string]any {
	return map[string]any{
		"active_upstream": resourceRelayMetrics.upstream.Load(), "active_downstream": resourceRelayMetrics.downstream.Load(),
		"reconnect_total": resourceRelayMetrics.reconnect.Load(), "coalesced_total": resourceRelayMetrics.coalesced.Load(),
		"dropped_total": resourceRelayMetrics.dropped.Load(), "auth_closed_total": resourceRelayMetrics.authClosed.Load(),
		"queue_high_water": resourceRelayMetrics.queueHighWater.Load(), "acknowledged_total": resourceRelayMetrics.acknowledged.Load(),
		"ack_latency_ms_total": resourceRelayMetrics.ackMillis.Load(),
	}
}

func resourceRelayQueueWater(n int) {
	want := uint64(n)
	for old := resourceRelayMetrics.queueHighWater.Load(); want > old; old = resourceRelayMetrics.queueHighWater.Load() {
		if resourceRelayMetrics.queueHighWater.CompareAndSwap(old, want) {
			return
		}
	}
}
