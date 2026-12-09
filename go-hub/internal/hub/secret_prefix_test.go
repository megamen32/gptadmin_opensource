package hub

import (
	"errors"
	"strings"
	"testing"
)

func TestPrefixedSecretPlaceholdersSubstituteAndRedact(t *testing.T) {
	input := map[string]any{"headers": map[string]any{"Authorization": map[string]any{"$secret": "fixture-token", "prefix": "Bearer "}}}
	if !containsSecretPlaceholder(input) {
		t.Fatal("prefixed secret not detected")
	}
	calls := 0
	out, values, err := substituteSecretPlaceholders(input, func(ref string) (string, error) {
		calls++
		if ref != "fixture-token" {
			t.Fatalf("wrong reference: %q", ref)
		}
		return "synthetic-owned-token", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got := out.(map[string]any)["headers"].(map[string]any)["Authorization"]
	if got != "Bearer synthetic-owned-token" || calls != 1 {
		t.Fatalf("prefixed substitution did not produce the complete header: %#v calls=%d", got, calls)
	}
	if _, ok := input["headers"].(map[string]any)["Authorization"].(map[string]any); !ok {
		t.Fatal("input was mutated")
	}
	redacted := redactSecretValues("Bearer synthetic-owned-token / synthetic-owned-token", values).(string)
	if strings.Contains(redacted, "synthetic-owned-token") {
		t.Fatal("prefixed secret escaped receipt redaction")
	}
}

func TestPrefixedSecretPlaceholdersRejectMalformedInput(t *testing.T) {
	cases := []struct {
		name  string
		value map[string]any
	}{
		{"non-string-prefix", map[string]any{"$secret": "fixture-token", "prefix": 17}},
		{"newline-prefix", map[string]any{"$secret": "fixture-token", "prefix": "Bearer \r\nX-Leak: "}},
		{"extra-field", map[string]any{"$secret": "fixture-token", "prefix": "Bearer ", "extra": true}},
		{"empty-reference", map[string]any{"$secret": " ", "prefix": "Bearer "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !containsSecretPlaceholder(tc.value) {
				t.Fatal("invalid prefixed placeholder must reach validation")
			}
			called := false
			_, _, err := substituteSecretPlaceholders(tc.value, func(string) (string, error) {
				called = true
				return "synthetic-token", nil
			})
			if err == nil || called {
				t.Fatalf("malformed placeholder must fail before resolving: err=%v called=%v", err, called)
			}
		})
	}
}

func TestPrefixedSecretPlaceholdersPropagateResolutionFailure(t *testing.T) {
	for _, name := range []string{"pending", "expired", "invalid"} {
		t.Run(name, func(t *testing.T) {
			want := errors.New("fixture " + name)
			out, values, err := substituteSecretPlaceholders(map[string]any{"$secret": "fixture-token", "prefix": "Bearer "}, func(string) (string, error) {
				return "", want
			})
			if !errors.Is(err, want) || out != nil || len(values) != 0 {
				t.Fatalf("resolution must fail closed: out=%#v values=%v err=%v", out, values, err)
			}
		})
	}
}
