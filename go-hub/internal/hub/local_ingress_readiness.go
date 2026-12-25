package hub

import (
	"net"
	"net/http"
)

const localIngressReadinessPath = "/_gptadmin/ingress-readyz"

// orderedFenceReason names which fence refused at the destination: independent
// mode serves only its own safe subset, another node is the routed writer, or
// this node is the routed writer but not writable yet.
func orderedFenceReason(ordered *orderedControl, expected string) string {
	switch {
	case expected == "independent":
		return "independent_mode_refused"
	case ordered == nil || ordered.id != expected:
		return "writer_changed"
	}
	return "writer_not_writable"
}

// A connector checks its own origin. Command and control-plane admission
// remain the responsibility of their respective handlers.
func (s *Server) withLocalIngressReadiness(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expected := r.Header.Get("X-GPTAdmin-Expected-Writer"); expected != "" {
			r.Header.Del("X-GPTAdmin-Expected-Writer")
			if expected == "independent" && s.independentRequest(r) {
				next.ServeHTTP(w, r)
				return
			}
			if s.ordered == nil || s.ordered.id != expected || !s.writableDestination(r.Context()) {
				writeJSON(w, 503, map[string]any{"detail": "ordered writer changed", "reason": orderedFenceReason(s.ordered, expected), "executed": false})
				return
			}
		}
		if r.URL.Path != localIngressReadinessPath {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || !net.ParseIP(host).IsLoopback() ||
			r.Header.Get("Forwarded") != "" || r.Header.Get("X-Forwarded-For") != "" ||
			r.Header.Get("Cf-Connecting-Ip") != "" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		if r.URL.Query().Get("role") == "coordinator" {
			s.orderedIngress(w, r)
			return
		}
		s.mu.Lock()
		ready := !s.taskRuntimeClosed && (!s.authContinuityEnabled() ||
			s.authInitialized && !s.authState.Pending && s.authState.Generation != 0)
		s.mu.Unlock()
		if ready && s.quorumNode != nil {
			ready = s.taskQuorumReplicaReady() == nil
		}
		status := http.StatusOK
		if !ready {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]any{"service": "gptadmin", "ready": ready})
	})
}
