package hub

import (
	"testing"
	"time"
)

// A secret synced from Bitwarden keeps its link through every path that
// replaces a record by name, and it cannot be forgotten or renamed here.

func syncedSecretForTest(t *testing.T, s *SecretStore, name, external, value string) string {
	t.Helper()
	meta := SecretRequestMeta{Name: name, Remember: true, External: external, ExternalHash: "hash-" + name}
	_, token, err := s.createNamedRequest(sharedVault, name, "GPTADMIN_SECRET", time.Minute, false, meta)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := s.ConsumeRequest(token, value)
	if err != nil {
		t.Fatal(err)
	}
	return ref.Ref
}

func TestSyncedSecretCannotBeForgotten(t *testing.T) {
	s := newTestSecretStore(t)
	ref := syncedSecretForTest(t, s, "router", "bitwarden:item-1", "pw-1")
	if _, err := s.Forget(ref, sharedVault); err == nil {
		t.Fatal("a synced secret was forgotten")
	}
	if _, err := s.ResolveRefOrName("router", sharedVault); err != nil {
		t.Fatalf("synced secret is gone: %v", err)
	}
}

func TestSyncedSecretIsNotReplacedByAnUnlinkedOne(t *testing.T) {
	s := newTestSecretStore(t)
	ref := syncedSecretForTest(t, s, "router", "bitwarden:item-1", "pw-1")
	_, token, err := s.createNamedRequest(sharedVault, "router", "GPTADMIN_SECRET", time.Minute, false, SecretRequestMeta{Name: "router", Remember: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConsumeRequest(token, "pw-2"); err == nil {
		t.Fatal("an unlinked secret replaced a synced one")
	}
	value, err := s.Resolve(ref, sharedVault)
	if err != nil || value != "pw-1" {
		t.Fatalf("synced value = %q, %v", value, err)
	}
}

func TestAdminReplaceKeepsTheBitwardenLink(t *testing.T) {
	s := newTestSecretStore(t)
	ref := syncedSecretForTest(t, s, "router", "bitwarden:item-1", "pw-1")
	if code := s.changeRemembered(vaultAction{Action: "replace", Ref: ref, Value: "pw-2"}, nil); code != 200 {
		t.Fatalf("replace status = %d", code)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found persistedSecretRequest
	for _, r := range s.requests {
		if r.Name == "router" && r.Status == "ready" {
			found = r
		}
	}
	if found.External != "bitwarden:item-1" || found.ExternalHash != "hash-router" {
		t.Fatalf("link lost after replace: %+v", found)
	}
}

func TestAdminDeleteAndRenameRefuseSyncedSecrets(t *testing.T) {
	s := newTestSecretStore(t)
	ref := syncedSecretForTest(t, s, "router", "bitwarden:item-1", "pw-1")
	if code := s.changeRemembered(vaultAction{Action: "delete", Ref: ref}, nil); code != 409 {
		t.Fatalf("delete status = %d, want 409", code)
	}
	if code := s.changeRemembered(vaultAction{Action: "update", Ref: ref, Name: "other", Visibility: "shared"}, nil); code != 409 {
		t.Fatalf("update status = %d, want 409", code)
	}
	if _, err := s.ResolveRefOrName("router", sharedVault); err != nil {
		t.Fatalf("synced secret changed: %v", err)
	}
}

func TestSyncedSecretMetaShowsSourceAndProblem(t *testing.T) {
	s := newTestSecretStore(t)
	syncedSecretForTest(t, s, "router", "bitwarden:item-1", "pw-1")
	found := s.Find(sharedVault, SecretQuery{Name: "router"})
	if len(found) != 1 || found[0].Source != "bitwarden" || found[0].SyncProblem != "" {
		t.Fatalf("meta = %+v", found)
	}
}
