package hub

import (
	"context"
	"testing"
	"time"
)

// Members poll the control snapshot several times a second. One slow request
// holding the generation gate must not queue that poll as a pending writer:
// sync.RWMutex would then block every new request behind it.
func TestControlSnapshotPollDoesNotBlockTheAuthGate(t *testing.T) {
	writer, _, _, _ := bearerAdmissionNodes(t)
	writer.authMu.RLock() // a slow request inside authSnapshotGate
	defer writer.authMu.RUnlock()
	polled := make(chan error, 1)
	go func() {
		_, err := writer.currentWriterControlBundle()
		polled <- err
	}()
	select {
	case err := <-polled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("an unchanged control snapshot waited for the exclusive gate")
	}
	if !writer.authMu.TryRLock() {
		t.Fatal("new requests are blocked behind the poll")
	}
	writer.authMu.RUnlock()
}

// A script may wait for a free sandbox or a long call. Its caller is already
// admitted, so it must not pin the generation gate meanwhile.
func TestCodeModeReleasesTheAuthGateBeforeItWaits(t *testing.T) {
	host := startCodeModeShellHost(t, func(string, map[string]any) (any, error) { return nil, nil })
	guard := &authAdmissionGuard{}
	r := codeModeHostRequest(t, host)
	host.server.authMu.RLock()
	released := make(chan struct{})
	guard.unlock = func() { host.server.authMu.RUnlock(); close(released) }
	r = r.WithContext(context.WithValue(r.Context(), authAdmissionReleaseKey{}, guard))
	out, status := codeModeRun(t, host.server, r, map[string]any{"code": "return 1"})
	if status != 200 {
		t.Fatalf("%d %v", status, out)
	}
	select {
	case <-released:
	default:
		t.Fatal("the script ran while holding the auth gate")
	}
}

func TestUnchangedControlBundleDecision(t *testing.T) {
	bundle := authSnapshot{Version: 1, WriterID: "local", Generation: 7, Tokens: &managedMCPTokenState{}, Clients: &oauthClientsState{}}
	served := bundle
	served.WriterID = "source"
	state := authSnapshotState{Generation: 7, Digest: authSnapshotDigest(served)}
	seen := controlObservation{state: state, ready: true}
	moved, stale, foreign := seen, seen, bundle
	moved.state.Generation++
	stale.state.Digest = "other"
	foreign.WriterID = "peer"
	for name, tc := range map[string]struct {
		before, after controlObservation
		bundle        authSnapshot
		want          bool
	}{
		"unchanged":         {seen, seen, bundle, true},
		"changed meanwhile": {seen, moved, bundle, false},
		"stopped writing":   {seen, controlObservation{state: state}, bundle, false},
		"new bytes":         {stale, stale, bundle, false},
		"another writer":    {seen, seen, foreign, false},
	} {
		if got, ok := unchangedControlBundle(tc.before, tc.after, tc.bundle, "local", "source"); ok != tc.want || ok && got.WriterID != "source" {
			t.Errorf("%s: served=%v bundle=%+v", name, ok, got)
		}
	}
}
