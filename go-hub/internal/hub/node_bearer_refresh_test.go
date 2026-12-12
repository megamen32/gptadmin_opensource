package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// These are real HTTP/private-store tests. The wrapper only controls response
// ordering at the writer boundary; authentication and snapshot apply are native.
func admissionRefreshHandler(member *Server, calls *atomic.Int32) http.Handler {
	guarded := http.HandlerFunc(member.requireCtl(func(w http.ResponseWriter, r *http.Request) {
		if err := authorizeToolCall(r, "shell:member-a", "shell_exec"); err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	return member.authSnapshotGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Middleware may clone a request while retaining its admission context.
		guarded.ServeHTTP(w, r.Clone(r.Context()))
	}))
}

func changeAdmissionProfile(t *testing.T, writer *Server) {
	t.Helper()
	_, err := writer.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		p := profiles["fixture"]
		p.Name = "changed before reader refresh"
		p.Version++
		profiles["fixture"] = p
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNodeBearerAdmissionCoalescesConcurrentRefresh(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	changeAdmissionProfile(t, writer)
	const callers = 4
	var proofs, snapshots, calls, prepared atomic.Int32
	allProofs := make(chan struct{})
	writerHandler := writer.Handler()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nodeBearerAdmissionPath {
			n := proofs.Add(1)
			if n <= callers {
				// Finish every native proof against the old generation before
				// releasing a response that can trigger the snapshot export.
				record := httptest.NewRecorder()
				writerHandler.ServeHTTP(&admissionDeadlineWriter{ResponseWriter: record}, r)
				if prepared.Add(1) == callers {
					close(allProofs)
				}
				select {
				case <-allProofs:
				case <-r.Context().Done():
					return
				}
				for name, values := range record.Header() {
					w.Header()[name] = values
				}
				w.WriteHeader(record.Code)
				_, _ = w.Write(record.Body.Bytes())
				return
			}
		}
		if r.URL.Path == "/admin/api/nodes/control-snapshot" {
			snapshots.Add(1)
		}
		writerHandler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	member.nodeIdentity.WriterURL = proxy.URL
	server := httptest.NewServer(admissionRefreshHandler(member, &calls))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	type result struct {
		status int
		err    error
	}
	results := make(chan result, callers)
	for i := 0; i < callers; i++ {
		go func() {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/mcp-relay/call", nil)
			if err != nil {
				results <- result{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- result{err: err}
				return
			}
			_ = resp.Body.Close()
			results <- result{status: resp.StatusCode}
		}()
	}
	for i := 0; i < callers; i++ {
		r := <-results
		if r.err != nil || r.status != http.StatusOK {
			t.Errorf("caller %d: status=%d err=%v", i, r.status, r.err)
		}
	}
	server.Close()
	if calls.Load() != callers || snapshots.Load() != 1 {
		t.Fatalf("dispatches=%d snapshots=%d; want %d dispatches and one refresh", calls.Load(), snapshots.Load(), callers)
	}
	if !member.authMu.TryLock() {
		t.Fatal("concurrent refresh leaked generation lock")
	}
	member.authMu.Unlock()
	if len(member.nodeBearerAdmissionSlots) != 0 {
		t.Fatal("admission slots leaked")
	}
}

func TestNodeBearerAdmissionRefreshStaysFailClosed(t *testing.T) {
	for _, kind := range []string{"foreign-token", "foreign-writer", "unchanged-snapshot", "conflict-after-refresh"} {
		t.Run(kind, func(t *testing.T) {
			writer, member, token, _ := bearerAdmissionNodes(t)
			var proofs, snapshots, calls atomic.Int32
			writerHandler := writer.Handler()
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/admin/api/nodes/control-snapshot" {
					snapshots.Add(1)
					writerHandler.ServeHTTP(w, r)
					return
				}
				if r.URL.Path != nodeBearerAdmissionPath {
					t.Error("unexpected writer endpoint")
					w.WriteHeader(404)
					return
				}
				proofs.Add(1)
				member.mu.Lock()
				state := member.authState
				member.mu.Unlock()
				proof := nodeBearerAdmission{WriterID: state.WriterID, Generation: state.Generation,
					AuthorityDigest: "conflicting-authority", TokenDigest: hashNodeSecret(token),
					Claims: map[string]any{"client_id": "fixture-oauth"}}
				if kind == "foreign-token" {
					proof.TokenDigest = "foreign"
				}
				if kind == "foreign-writer" {
					proof.WriterID = "foreign"
				}
				writeJSON(w, http.StatusOK, proof)
			}))
			defer proxy.Close()
			member.nodeIdentity.WriterURL = proxy.URL
			if kind == "conflict-after-refresh" {
				changeAdmissionProfile(t, writer)
			}
			server := httptest.NewServer(admissionRefreshHandler(member, &calls))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/mcp-relay/call", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			server.Close()
			wantProofs, wantSnapshots := int32(1), int32(0)
			if kind == "unchanged-snapshot" || kind == "conflict-after-refresh" {
				wantSnapshots = 1
			}
			if kind == "conflict-after-refresh" {
				wantProofs = 2
			}
			wantStatus := http.StatusBadGateway
			if kind == "foreign-writer" {
				wantStatus = http.StatusConflict
			}
			if resp.StatusCode != wantStatus || calls.Load() != 0 ||
				proofs.Load() != wantProofs || snapshots.Load() != wantSnapshots {
				t.Fatalf("status=%d dispatches=%d proofs=%d snapshots=%d; want %d/0/%d/%d",
					resp.StatusCode, calls.Load(), proofs.Load(), snapshots.Load(), wantStatus, wantProofs, wantSnapshots)
			}
			if !member.authMu.TryLock() {
				t.Fatal("failed refresh leaked generation lock")
			}
			member.authMu.Unlock()
		})
	}
}

func TestNodeBearerAdmissionRefreshHonorsCancellation(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	changeAdmissionProfile(t, writer)
	entered, finished := make(chan struct{}), make(chan struct{})
	writerHandler := writer.Handler()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/api/nodes/control-snapshot" {
			close(entered)
			<-r.Context().Done()
			close(finished)
			return
		}
		writerHandler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	member.nodeIdentity.WriterURL = proxy.URL
	var calls atomic.Int32
	server := httptest.NewServer(admissionRefreshHandler(member, &calls))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/mcp-relay/call", nil)
		if err != nil {
			done <- err
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(4 * time.Second):
		t.Fatal("refresh did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("request error=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled admission did not finish")
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot fetch ignored cancellation")
	}
	server.Close()
	if calls.Load() != 0 {
		t.Fatal("cancelled request executed")
	}
	if !member.authMu.TryLock() {
		t.Fatal("cancelled refresh leaked generation lock")
	}
	member.authMu.Unlock()
	member.memberAuthRefreshMu.Lock()
	pending := member.memberAuthRefreshDone != nil
	member.memberAuthRefreshMu.Unlock()
	if pending || len(member.nodeBearerAdmissionSlots) != 0 {
		t.Fatal("cancelled refresh retained work or capacity")
	}
}
