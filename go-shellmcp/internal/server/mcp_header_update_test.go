package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
)

// This fixture verifies only transaction ordering/copy semantics. It is not
// evidence for real vault persistence, supervisor CAS, auth or MCP sessions.
type headerTestEntry struct {
	ref, endpoint string
	values        map[string]string
}

type headerTestStore struct {
	entries   map[string]headerTestEntry
	events    []string
	next      int
	storeErr  error
	removeErr map[string]error
}

func newHeaderTestStore() (*headerTestStore, protectedMCPHeaderIdentity) {
	previous := protectedMCPHeaderIdentity{Ref: "child", URL: "https://same.example/mcp", CredentialID: "old-id"}
	return &headerTestStore{
		entries:   map[string]headerTestEntry{"old-id": {previous.Ref, previous.URL, map[string]string{"Authorization": "Bearer old-synthetic"}}},
		removeErr: make(map[string]error),
	}, previous
}

func (s *headerTestStore) StoreHeaders(ref, endpoint string, values map[string]string) (string, error) {
	if s.storeErr != nil {
		return "", s.storeErr
	}
	s.next++
	id := fmt.Sprintf("new-id-%d", s.next)
	s.events = append(s.events, "stage:"+id)
	s.entries[id] = headerTestEntry{ref, endpoint, maps.Clone(values)}
	return id, nil
}

func (s *headerTestStore) Headers(id, ref, endpoint string) (map[string]string, error) {
	s.events = append(s.events, "read:"+id)
	entry, ok := s.entries[id]
	if !ok || entry.ref != ref || entry.endpoint != endpoint {
		return nil, errors.New("protected MCP headers are unavailable")
	}
	return maps.Clone(entry.values), nil
}

func (s *headerTestStore) RemoveHeaders(id string) error {
	s.events = append(s.events, "remove:"+id)
	if err := s.removeErr[id]; err != nil {
		return err
	}
	delete(s.entries, id)
	return nil
}

func TestProtectedHeaderInputPreservesFormAndNativeSemantics(t *testing.T) {
	native, err := parseProtectedMCPHeaderInput(map[string]any{})
	if err != nil || native.Clear || native.Present {
		t.Fatalf("native omission must preserve auth: %+v %v", native, err)
	}
	form, err := parseProtectedMCPHeaderInput(map[string]any{"admin_attached": true})
	if err != nil || !form.Clear || form.Present {
		t.Fatalf("explicit form replacement must retain upstream removal semantics: %+v %v", form, err)
	}
	t.Setenv("MCP_HEADER_TEST_VALUE", "must-not-be-read")
	values := map[string]string{"authorization": "Bearer ${MCP_HEADER_TEST_VALUE}"}
	input, err := parseProtectedMCPHeaderInput(map[string]any{"admin_attached": true, "protected_headers": values})
	if err != nil || input.Clear || !input.Present || input.Values["Authorization"] != "Bearer ${MCP_HEADER_TEST_VALUE}" {
		t.Fatalf("protected values must remain literal: %+v %v", input, err)
	}
	values["authorization"] = "mutated"
	if input.Values["Authorization"] != "Bearer ${MCP_HEADER_TEST_VALUE}" {
		t.Fatal("parsed header values alias the input map")
	}
}

func TestProtectedHeaderInputRejectsAmbiguousOrInvalidValues(t *testing.T) {
	cases := []map[string]any{
		{"protected_headers": nil},
		{"protected_headers": map[string]any{}},
		{"protected_headers": map[string]any{"Authorization": 5}},
		{"protected_headers": map[string]string{"X-Test": "value\r\nInjected: yes"}},
		{"protected_headers": map[string]string{"bad header": "value"}},
		{"protected_headers": map[string]string{"X-Test": " "}},
		{"protected_headers": map[string]string{"Authorization": "a", "authorization": "b"}},
		{"admin_attached": "true"},
		{"header_credential": "caller-supplied-id"},
	}
	for i, config := range cases {
		if _, err := parseProtectedMCPHeaderInput(config); err == nil {
			t.Errorf("case %d unexpectedly accepted", i)
		}
	}
}

func TestProtectedHeaderNativeOmissionPreservesHiddenCredential(t *testing.T) {
	store, previous := newHeaderTestStore()
	candidate := previous
	candidate.CredentialID = "untrusted-candidate-id"
	outcome, err := applyProtectedMCPHeaderUpdate(store, &previous, candidate, protectedMCPHeaderInput{}, func(id string) (bool, error) {
		store.events = append(store.events, "commit:"+id)
		if id != previous.CredentialID {
			t.Fatal("hidden credential was dropped or replaced")
		}
		return false, nil
	}, func() error { t.Fatal("unchanged definition must not close a session"); return nil })
	if err != nil || !outcome.Committed || outcome.Changed || !outcome.HasProtectedHeaders || len(store.entries) != 1 {
		t.Fatalf("unexpected result: %+v %v", outcome, err)
	}
	if !reflect.DeepEqual(store.events, []string{"commit:old-id"}) {
		t.Fatalf("omission changed the credential store: %v", store.events)
	}
	encoded, _ := json.Marshal(outcome)
	if strings.Contains(string(encoded), previous.CredentialID) || strings.Contains(string(encoded), "old-synthetic") || !strings.Contains(string(encoded), `"has_protected_headers":true`) {
		t.Fatalf("unsafe credential readback: %s", encoded)
	}
}

func TestProtectedHeaderOmissionRejectsDifferentRefOrExactEndpoint(t *testing.T) {
	for _, candidate := range []protectedMCPHeaderIdentity{
		{Ref: "other", URL: "https://same.example/mcp"},
		{Ref: "child", URL: "https://same.example/other"},
		{Ref: "child", URL: "https://SAME.example/mcp"},
		{Ref: "child", URL: ""},
	} {
		store, previous := newHeaderTestStore()
		_, err := applyProtectedMCPHeaderUpdate(store, &previous, candidate, protectedMCPHeaderInput{}, func(string) (bool, error) {
			t.Fatal("retarget reached commit without credential resupply")
			return false, nil
		}, func() error { t.Fatal("retarget closed a session"); return nil })
		if err == nil || len(store.events) != 0 || len(store.entries) != 1 {
			t.Fatalf("implicit retarget was not refused atomically: %v %v", err, store.events)
		}
	}
}

func TestProtectedHeaderIdenticalResupplyReusesIDAndAvoidsClose(t *testing.T) {
	store, previous := newHeaderTestStore()
	for n := 0; n < 2; n++ {
		outcome, err := applyProtectedMCPHeaderUpdate(store, &previous, previous, protectedMCPHeaderInput{Present: true, Values: map[string]string{"authorization": "Bearer old-synthetic"}}, func(id string) (bool, error) {
			store.events = append(store.events, "commit:"+id)
			if id != "old-id" {
				t.Fatal("identical protected input allocated a new identity")
			}
			return false, nil
		}, func() error { t.Fatal("identical protected input closed the live session"); return nil })
		if err != nil || outcome.Changed || !outcome.Committed {
			t.Fatalf("unexpected result: %+v %v", outcome, err)
		}
	}
	if store.next != 0 || len(store.entries) != 1 {
		t.Fatal("identical resupply staged or deleted a credential")
	}
}

func TestProtectedHeaderRotationPublishesThenClosesThenRetires(t *testing.T) {
	store, previous := newHeaderTestStore()
	candidate := previous
	candidate.URL = "https://new.example/mcp"
	var published string
	outcome, err := applyProtectedMCPHeaderUpdate(store, &previous, candidate, protectedMCPHeaderInput{Present: true, Values: map[string]string{"Authorization": "Bearer new-synthetic"}}, func(id string) (bool, error) {
		store.events = append(store.events, "commit:"+id)
		if _, exists := store.entries["old-id"]; !exists {
			t.Fatal("old credential was removed before commit")
		}
		published = id
		return true, nil
	}, func() error {
		store.events = append(store.events, "close")
		if published == "" {
			t.Fatal("session close preceded publication")
		}
		if _, exists := store.entries["old-id"]; !exists {
			t.Fatal("old credential was removed before session close")
		}
		return nil
	})
	if err != nil || !outcome.Committed || !outcome.Changed || published != "new-id-1" {
		t.Fatalf("unexpected result: %+v %v", outcome, err)
	}
	if !reflect.DeepEqual(store.events, []string{"stage:new-id-1", "commit:new-id-1", "close", "remove:old-id"}) {
		t.Fatalf("wrong transaction order: %v", store.events)
	}
	if len(store.entries) != 1 || store.entries[published].endpoint != candidate.URL {
		t.Fatal("wrong credential remained after rotation")
	}
}

func TestProtectedHeaderConditionalFailureRollsBackOnlyNewCredential(t *testing.T) {
	for _, failure := range []error{errors.New("revision conflict"), errors.New("registry persistence failed")} {
		store, previous := newHeaderTestStore()
		outcome, err := applyProtectedMCPHeaderUpdate(store, &previous, previous, protectedMCPHeaderInput{Present: true, Values: map[string]string{"Authorization": "Bearer replacement"}}, func(id string) (bool, error) {
			store.events = append(store.events, "commit:"+id)
			return false, failure
		}, func() error { t.Fatal("failed CAS/persistence closed the previous session"); return nil })
		if !errors.Is(err, failure) || outcome.Committed || outcome.CredentialID != "old-id" {
			t.Fatalf("wrong failed-commit result: %+v %v", outcome, err)
		}
		if len(store.entries) != 1 || store.entries["old-id"].values["Authorization"] != "Bearer old-synthetic" {
			t.Fatal("failed commit lost or mutated the previous credential")
		}
		if !reflect.DeepEqual(store.events, []string{"read:old-id", "stage:new-id-1", "commit:new-id-1", "remove:new-id-1"}) {
			t.Fatalf("wrong rollback: %v", store.events)
		}
	}
}

func TestProtectedHeaderPreservedIDIsNotRetiredAfterOtherConfigChanges(t *testing.T) {
	store, previous := newHeaderTestStore()
	closes := 0
	outcome, err := applyProtectedMCPHeaderUpdate(store, &previous, previous, protectedMCPHeaderInput{}, func(string) (bool, error) { return true, nil }, func() error { closes++; return nil })
	if err != nil || !outcome.Changed || closes != 1 || len(store.entries) != 1 || len(store.events) != 0 {
		t.Fatalf("reused credential was retired: %+v %v %v", outcome, err, store.events)
	}
}

func TestProtectedHeaderFormAuthRemovalRemainsExplicit(t *testing.T) {
	store, previous := newHeaderTestStore()
	input, err := parseProtectedMCPHeaderInput(map[string]any{"admin_attached": true})
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := applyProtectedMCPHeaderUpdate(store, &previous, previous, input, func(id string) (bool, error) {
		store.events = append(store.events, "commit:"+id)
		if id != "" {
			t.Fatal("explicit form auth removal preserved the old credential")
		}
		return true, nil
	}, func() error { store.events = append(store.events, "close"); return nil })
	if err != nil || outcome.HasProtectedHeaders || len(store.entries) != 0 {
		t.Fatalf("explicit removal failed: %+v %v", outcome, err)
	}
	if !reflect.DeepEqual(store.events, []string{"commit:", "close", "remove:old-id"}) {
		t.Fatalf("wrong removal order: %v", store.events)
	}
}

func TestProtectedHeaderPostCommitFailureDoesNotRollbackPublishedCredential(t *testing.T) {
	for _, phase := range []string{"close", "retire"} {
		store, previous := newHeaderTestStore()
		failure := errors.New("cleanup failure")
		if phase == "retire" {
			store.removeErr["old-id"] = failure
		}
		outcome, err := applyProtectedMCPHeaderUpdate(store, &previous, previous, protectedMCPHeaderInput{Present: true, Values: map[string]string{"Authorization": "Bearer replacement"}}, func(string) (bool, error) { return true, nil }, func() error {
			if phase == "close" {
				return failure
			}
			return nil
		})
		if !errors.Is(err, failure) || !outcome.Committed || !outcome.CleanupPending || outcome.CredentialID != "new-id-1" || len(store.entries) != 2 {
			t.Fatalf("post-commit %s failure misreported or removed a needed credential: %+v %v", phase, outcome, err)
		}
	}
}
