package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
)

// The policy namespace replicates to every node, while its instruction sets
// are provisioned locally. A node that lacks the set must still boot (the
// 2026-12-05 server-100 crash loop): the profile keeps its restrictions and
// withholds only its instruction context.
func TestOrderedBootSurvivesReplicatedProfileWithMissingInstructionSet(t *testing.T) {
	cfg := FromEnv()
	cfg.MeshMode = "ordered"
	cfg.ConfigDir = t.TempDir()
	cfg.OrderedConfigFile = filepath.Join(cfg.ConfigDir, "missing-ordered.json")
	cfg.QuorumConfigFile = filepath.Join(cfg.ConfigDir, "legacy-raft.json")
	cfg.AuthMode = "writer"
	store, err := quorum.OpenOrderedLwwStore(filepath.Join(cfg.ConfigDir, "ordered-control.json"), "node-local")
	if err != nil {
		t.Fatal(err)
	}
	profile := AccessProfile{ID: "qa-replicated", Name: "QA", InstructionSetID: "qa-instructions", AccessMode: accessModeReadonly, ApprovalMode: approvalModeReadOnly, Version: 1}
	raw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := commitOrderedChanges(&orderedControl{OrderedLwwStore: store}, []quorum.Mutation{{Namespace: "policy", Key: profile.ID, Record: quorum.Record{Value: raw}}}); err != nil {
		t.Fatal(err)
	}

	s := New(cfg)
	if err := s.startOrdered(context.Background()); err != nil {
		t.Fatalf("replicated profile without a local instruction set stopped the node: %v", err)
	}
	s.mu.Lock()
	loaded, bound := s.accessProfiles[profile.ID]
	dangling := append([]string(nil), s.danglingAccessProfiles...)
	s.mu.Unlock()
	if !bound {
		t.Fatal("profile restrictions were dropped")
	}
	if len(dangling) != 1 || dangling[0] != profile.ID {
		t.Fatalf("dangling profiles not reported: %v", dangling)
	}
	if _, _, err := s.instructionDocument(requestWithAccessProfile(httptest.NewRequest(http.MethodGet, "/", nil), loaded)); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("instruction context of the missing set did not fail closed: %v", err)
	}
	w := httptest.NewRecorder()
	s.healthz(w, httptest.NewRequest("GET", "/healthz", nil))
	if !strings.Contains(w.Body.String(), `"access_profiles_dangling":["`+profile.ID+`"]`) {
		t.Fatalf("healthz does not report the dangling profile: %s", w.Body.String())
	}
}
