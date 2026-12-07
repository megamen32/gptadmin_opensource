package hub

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func newVaultTestStore(t *testing.T, now func() time.Time) *SecretStore {
	t.Helper()
	dir := t.TempDir()
	store, err := NewSecretStore(filepath.Join(dir, "config"), filepath.Join(dir, "store"), filepath.Join(dir, "config", "key"), now)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestNormalizeSecretScope(t *testing.T) {
	cases := map[string]string{
		"https://www.GitHub.com/login?x=1": "github.com",
		"accounts.google.com":              "accounts.google.com",
		"Telegram Desktop":                 "telegram desktop",
		"ssh:node-100":                   "ssh:node-100",
		"":                                 "",
	}
	for in, want := range cases {
		if got := normalizeSecretScope(in); got != want {
			t.Errorf("normalizeSecretScope(%q) = %q, want %q", in, got, want)
		}
	}
	if !scopeMatches("google.com", "accounts.google.com") || scopeMatches("google.com", "notgoogle.com") {
		t.Fatal("subdomain matching is wrong")
	}
}

func TestRememberedSecretIsFoundReplacedResolvedByNameAndForgotten(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	store := newVaultTestStore(t, func() time.Time { return clock })
	meta := SecretRequestMeta{Name: "carevio", Scope: []string{"https://www.carevio.example/login"}, Account: "admin", Remember: true}
	if found := store.Find("owner", SecretQuery{Scope: "carevio.example"}); len(found) != 0 {
		t.Fatalf("pending request must not be found: %v", found)
	}
	_, token, err := store.createNamedRequest("owner", "Carevio", "GPTADMIN_SECRET", time.Minute, true, meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConsumeRequest(token, "first"); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(48 * time.Hour) // remembered secrets outlive the link TTL
	found := store.Find("owner", SecretQuery{Scope: "https://app.carevio.example/x"})
	if len(found) != 1 || found[0].Account != "admin" || found[0].Scope[0] != "carevio.example" {
		t.Fatalf("find by scope: %+v", found)
	}
	if other := store.Find("someone-else", SecretQuery{}); len(other) != 0 {
		t.Fatal("secrets leaked across owners")
	}
	for i := 0; i < 2; i++ { // remembered secrets are reusable, never single-use
		if value, err := store.ResolveRefOrName("carevio", "owner"); err != nil || value != "first" {
			t.Fatalf("resolve by name: %q %v", value, err)
		}
	}
	_, token, err = store.createNamedRequest("owner", "Carevio", "GPTADMIN_SECRET", time.Minute, false, meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConsumeRequest(token, "second"); err != nil {
		t.Fatal(err)
	}
	if found := store.Find("owner", SecretQuery{Name: "carevio"}); len(found) != 1 {
		t.Fatalf("replacement must retire the old secret: %+v", found)
	}
	if value, _ := store.ResolveRefOrName(found[0].Ref, "owner"); value != "" {
		t.Fatal("old ref must no longer resolve")
	}
	if value, err := store.ResolveRefOrName("carevio", "owner"); err != nil || value != "second" {
		t.Fatalf("resolve replaced: %q %v", value, err)
	}
	if _, err := store.Forget("carevio", "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveRefOrName("carevio", "owner"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("forgotten secret resolved: %v", err)
	}
}

func TestSubstituteSecretPlaceholdersLeavesInputUntouched(t *testing.T) {
	args := map[string]any{"ref": "bezbrowser", "arguments": map[string]any{"tabId": 3, "password": map[string]any{"$secret": "carevio"},
		"list": []any{map[string]any{"$secret": "x"}, "plain"}, "notPlaceholder": map[string]any{"$secret": "y", "extra": 1}}}
	if !containsSecretPlaceholder(args) {
		t.Fatal("placeholder not detected")
	}
	out, used, err := substituteSecretPlaceholders(args, func(ref string) (string, error) { return "v-" + ref, nil })
	if err != nil {
		t.Fatal(err)
	}
	inner := out.(map[string]any)["arguments"].(map[string]any)
	if inner["password"] != "v-carevio" || inner["list"].([]any)[0] != "v-x" || len(used) != 2 {
		t.Fatalf("substitution: %+v %v", inner, used)
	}
	if _, ok := args["arguments"].(map[string]any)["password"].(map[string]any); !ok {
		t.Fatal("input was mutated")
	}
	if _, _, err := substituteSecretPlaceholders(args, func(string) (string, error) { return "", ErrSecretNotFound }); !errors.Is(err, ErrSecretNotFound) {
		t.Fatal("resolve error must propagate")
	}
}
