package hub

import (
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

type durableProbeStage string
type durableProbeCredentialClass string

const (
	durableProbeRequireShell      durableProbeStage = "require_shell"
	durableProbeQueueOwnership    durableProbeStage = "queue_ownership"
	durableProbeForwardedResponse durableProbeStage = "forwarded_response"

	durableProbeNoCredential     durableProbeCredentialClass = "none"
	durableProbeSharedCredential durableProbeCredentialClass = "shared"
	durableProbeLocalCredential  durableProbeCredentialClass = "local"
	durableProbeBoundCredential  durableProbeCredentialClass = "bound"
	durableProbeMemberCredential durableProbeCredentialClass = "member_node"
)

type durableProbeDiagnostic struct {
	mu   sync.Mutex
	last map[durableProbeStage]time.Time
}

func isDurableProbe(r *http.Request) bool {
	if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/queue/") {
		return false
	}
	name, operation, ok := strings.Cut(strings.Trim(strings.TrimPrefix(r.URL.Path, "/queue/"), "/"), "/")
	return ok && name != "" && operation == "durable-capability"
}

func (d *durableProbeDiagnostic) denied(r *http.Request, stage durableProbeStage, expected durableProbeCredentialClass, status int) {
	if (status != http.StatusUnauthorized && status != http.StatusForbidden) || !isDurableProbe(r) {
		return
	}
	d.mu.Lock()
	now := time.Now()
	if now.Sub(d.last[stage]) < time.Minute {
		d.mu.Unlock()
		return
	}
	if d.last == nil {
		d.last = make(map[durableProbeStage]time.Time, 3)
	}
	d.last[stage] = now
	d.mu.Unlock()
	// No request/target fields: this is local operator diagnostics only. The
	// class describes the policy selected by the Hub, not a received secret.
	log.Printf("durable_queue_probe_denied stage=%s expected_credential=%s status=%d", stage, expected, status)
}
