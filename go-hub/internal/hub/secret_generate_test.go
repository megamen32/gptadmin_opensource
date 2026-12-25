package hub

import (
	"bytes"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
)

func TestParseGenerateArg(t *testing.T) {
	tests := []struct {
		name    string
		raw     any
		want    generateOptions
		wantOn  bool
		wantErr bool
	}{
		{name: "absent", raw: nil, want: generateOptions{Length: 24, Symbols: true}},
		{name: "false", raw: false, want: generateOptions{Length: 24, Symbols: true}},
		{name: "true defaults", raw: true, want: generateOptions{Length: 24, Symbols: true}, wantOn: true},
		{name: "length and symbols", raw: map[string]any{"length": float64(40), "symbols": false}, want: generateOptions{Length: 40}, wantOn: true},
		{name: "minimum length", raw: map[string]any{"length": 12}, want: generateOptions{Length: 12, Symbols: true}, wantOn: true},
		{name: "maximum length", raw: map[string]any{"length": float64(128)}, want: generateOptions{Length: 128, Symbols: true}, wantOn: true},
		{name: "too short", raw: map[string]any{"length": 11}, wantErr: true},
		{name: "too long", raw: map[string]any{"length": 129}, wantErr: true},
		{name: "fractional", raw: map[string]any{"length": 20.5}, wantErr: true},
		{name: "string length", raw: map[string]any{"length": "20"}, wantErr: true},
		{name: "symbols not bool", raw: map[string]any{"symbols": "no"}, wantErr: true},
		{name: "unknown key", raw: map[string]any{"charset": "ascii"}, wantErr: true},
		{name: "wrong type", raw: "yes", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, on, err := parseGenerateArg(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if on != tc.wantOn || got != tc.want {
				t.Fatalf("got %+v on=%v, want %+v on=%v", got, on, tc.want, tc.wantOn)
			}
		})
	}
}

func TestGenerateArgsError(t *testing.T) {
	tests := []struct {
		name    string
		args    map[string]any
		target  string
		scope   []string
		wantErr bool
	}{
		{name: "named", args: map[string]any{}, target: "router"},
		{name: "scope only", args: map[string]any{}, scope: []string{"example.com"}},
		{name: "neither name nor scope", args: map[string]any{}, wantErr: true},
		{name: "single_use true", args: map[string]any{"single_use": true}, target: "router", wantErr: true},
		{name: "single_use false is harmless", args: map[string]any{"single_use": false}, target: "router"},
		{name: "remember true", args: map[string]any{"remember": true}, target: "router"},
		{name: "remember false is ignored", args: map[string]any{"remember": false}, target: "router"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := generateArgsError(tc.args, tc.target, tc.scope)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestGenerateSecretValueProperties(t *testing.T) {
	tests := []struct {
		name    string
		opts    generateOptions
		allowed string
		classes []string
	}{
		{name: "default", opts: generateOptions{Length: 24, Symbols: true}, allowed: generatedLowerChars + generatedUpperChars + generatedDigitChars + generatedSymbolChars,
			classes: []string{generatedLowerChars, generatedUpperChars, generatedDigitChars, generatedSymbolChars}},
		{name: "no symbols", opts: generateOptions{Length: 30}, allowed: generatedLowerChars + generatedUpperChars + generatedDigitChars,
			classes: []string{generatedLowerChars, generatedUpperChars, generatedDigitChars}},
		{name: "minimum with symbols", opts: generateOptions{Length: 12, Symbols: true}, allowed: generatedLowerChars + generatedUpperChars + generatedDigitChars + generatedSymbolChars,
			classes: []string{generatedLowerChars, generatedUpperChars, generatedDigitChars, generatedSymbolChars}},
		{name: "maximum", opts: generateOptions{Length: 128, Symbols: true}, allowed: generatedLowerChars + generatedUpperChars + generatedDigitChars + generatedSymbolChars,
			classes: []string{generatedLowerChars, generatedUpperChars, generatedDigitChars, generatedSymbolChars}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 200; i++ {
				got, err := generateSecretValue(rand.Reader, tc.opts)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != tc.opts.Length {
					t.Fatalf("length %d, want %d", len(got), tc.opts.Length)
				}
				for _, char := range got {
					if !strings.ContainsRune(tc.allowed, char) {
						t.Fatalf("character %q outside the allowed set", char)
					}
				}
				for _, class := range tc.classes {
					if !strings.ContainsAny(got, class) {
						t.Fatalf("missing class %q in generated value", class)
					}
				}
				if strings.ContainsAny(got, "'\"\\ $`<>&") {
					t.Fatalf("forbidden character in generated value")
				}
			}
		})
	}
}

func TestGenerateSecretValueIsDeterministicForReader(t *testing.T) {
	opts := generateOptions{Length: 16, Symbols: true}
	seed := bytes.Repeat([]byte{0x5a, 0xa5, 0x01, 0xfe}, 64)
	first, err := generateSecretValue(bytes.NewReader(seed), opts)
	if err != nil {
		t.Fatal(err)
	}
	second, err := generateSecretValue(bytes.NewReader(seed), opts)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("same reader gave %q and %q", first, second)
	}
}

func TestGenerateSecretValuePropagatesReaderError(t *testing.T) {
	boom := errors.New("entropy source failed")
	_, err := generateSecretValue(failingReader{err: boom}, generateOptions{Length: 12, Symbols: true})
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want entropy failure", err)
	}
}

func TestGenerateSecretValueRejectsImpossibleLength(t *testing.T) {
	if _, err := generateSecretValue(rand.Reader, generateOptions{Length: 2}); err == nil {
		t.Fatal("expected an error for a length below the class count")
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func generatedRequest(ref, owner, name string, scope []string, account, status string, remember bool) persistedSecretRequest {
	return persistedSecretRequest{Ref: ref, OwnerFingerprint: owner, Name: name, Scope: scope, Account: account,
		Status: status, Remember: remember, Label: "label", EnvName: "ENV_NAME", TokenHash: "h-" + ref}
}

func ownerOnly(owner string) func(persistedSecretRequest) bool {
	return func(r persistedSecretRequest) bool { return r.OwnerFingerprint == owner }
}

func TestPlanGenerate(t *testing.T) {
	const owner = "owner-a"
	base := map[string]persistedSecretRequest{
		"r-current": generatedRequest("r-current", owner, "router", nil, "", "ready", true),
		"r-new":     generatedRequest("r-new", owner, "router.new", nil, "", "ready", true),
		"r-other":   generatedRequest("r-other", owner, "mail", nil, "", "ready", true),
		"r-pending": generatedRequest("r-pending", owner, "pending", nil, "", "pending", true),
		"r-scoped":  generatedRequest("r-scoped", owner, "", []string{"example.com"}, "alice", "ready", true),
		"r-shared":  generatedRequest("r-shared", "vault:shared", "shared-pw", nil, "", "ready", true),
	}
	tests := []struct {
		name     string
		requests map[string]persistedSecretRequest
		target   string
		scope    []string
		account  string
		want     generatedPlan
	}{
		{name: "fresh name is created", requests: base, target: "nas", want: generatedPlan{Action: generatePlanCreate, Name: "nas"}},
		{name: "existing name is kept and replacement planned", requests: base, target: "mail",
			want: generatedPlan{Action: generatePlanReplace, Name: "mail.new", Current: "r-other"}},
		{name: "existing NAME.new is returned again", requests: base, target: "router",
			want: generatedPlan{Action: generatePlanExisting, Name: "router.new", Existing: "r-new", Current: "r-current"}},
		{name: "pending NAME.new is not a retry target", requests: map[string]persistedSecretRequest{
			"r-pending": generatedRequest("r-pending", owner, "pending.new", nil, "", "pending", true)}, target: "pending",
			want: generatedPlan{Action: generatePlanCreate, Name: "pending"}},
		{name: "shared name is not visible so it is not replaced", requests: base, target: "shared-pw",
			want: generatedPlan{Action: generatePlanCreate, Name: "shared-pw"}},
		{name: "scope with no name is refused when a match exists", requests: base, scope: []string{"www.example.com"}, account: "alice",
			want: generatedPlan{Action: generatePlanRefuse, Current: "r-scoped"}},
		{name: "scope with another account is created", requests: base, scope: []string{"example.com"}, account: "bob",
			want: generatedPlan{Action: generatePlanCreate}},
		{name: "fresh scope is created", requests: base, scope: []string{"new.example.org"},
			want: generatedPlan{Action: generatePlanCreate}},
		{name: "neither name nor scope is refused", requests: base,
			want: generatedPlan{Action: generatePlanRefuse, Refusal: "generate needs name or scope"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := planGenerate(tc.requests, ownerOnly(owner), owner, tc.target, tc.scope, tc.account)
			if tc.want.Action == generatePlanRefuse && tc.want.Refusal == "" {
				if got.Action != generatePlanRefuse || got.Current != tc.want.Current || got.Refusal == "" {
					t.Fatalf("got %+v", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestPlanGeneratePrefersOwnSecrets(t *testing.T) {
	const owner = "owner-a"
	all := func(persistedSecretRequest) bool { return true }
	requests := map[string]persistedSecretRequest{
		"a-shared":     generatedRequest("a-shared", "vault:shared", "router", nil, "", "ready", true),
		"a-shared-new": generatedRequest("a-shared-new", "vault:shared", "router.new", nil, "", "ready", true),
		"r-own":        generatedRequest("r-own", owner, "router", nil, "", "ready", true),
	}
	if got, want := planGenerate(requests, all, owner, "router", nil, ""), (generatedPlan{Action: generatePlanReplace, Name: "router.new", Current: "r-own"}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	delete(requests, "r-own")
	if got := planGenerate(requests, all, owner, "router", nil, ""); got.Current != "a-shared" {
		t.Fatalf("a shared secret is current when there is no own one: %+v", got)
	}
}

func TestPlanPromote(t *testing.T) {
	const owner = "owner-a"
	withPair := func(extra ...persistedSecretRequest) map[string]persistedSecretRequest {
		out := map[string]persistedSecretRequest{
			"r-old": generatedRequest("r-old", owner, "router", nil, "", "ready", true),
			"r-new": generatedRequest("r-new", owner, "router.new", nil, "", "ready", true),
		}
		for _, request := range extra {
			out[request.Ref] = request
		}
		return out
	}
	t.Run("promotes and keeps previous as NAME.old", func(t *testing.T) {
		requests := withPair()
		plan := planPromote(requests, ownerOnly(owner), owner, "router")
		if plan.Refusal != "" {
			t.Fatalf("refused: %s", plan.Refusal)
		}
		if plan.Current != "r-old" || plan.Next != "r-new" || plan.Previous != "" {
			t.Fatalf("refs %+v", plan)
		}
		if plan.Requests["r-old"].Name != "router.old" || plan.Requests["r-new"].Name != "router" {
			t.Fatalf("names after promote: %q %q", plan.Requests["r-old"].Name, plan.Requests["r-new"].Name)
		}
		if len(plan.Requests) != 2 {
			t.Fatalf("expected no removal, got %d entries", len(plan.Requests))
		}
		if requests["r-old"].Name != "router" || requests["r-new"].Name != "router.new" {
			t.Fatal("input map was modified")
		}
	})
	t.Run("replaces an earlier NAME.old only", func(t *testing.T) {
		requests := withPair(generatedRequest("r-prev", owner, "router.old", nil, "", "ready", true),
			generatedRequest("r-mail", owner, "mail", nil, "", "ready", true))
		plan := planPromote(requests, ownerOnly(owner), owner, "router")
		if plan.Previous != "r-prev" {
			t.Fatalf("previous = %q", plan.Previous)
		}
		if _, kept := plan.Requests["r-prev"]; kept {
			t.Fatal("earlier NAME.old should be removed")
		}
		if _, kept := plan.Requests["r-mail"]; !kept || len(plan.Requests) != 3 {
			t.Fatalf("unrelated secret touched: %d entries", len(plan.Requests))
		}
	})
	refusals := []struct {
		name     string
		requests map[string]persistedSecretRequest
		target   string
		owner    string
	}{
		{name: "no current secret", requests: map[string]persistedSecretRequest{
			"r-new": generatedRequest("r-new", owner, "router.new", nil, "", "ready", true)}, target: "router"},
		{name: "no NAME.new", requests: map[string]persistedSecretRequest{
			"r-old": generatedRequest("r-old", owner, "router", nil, "", "ready", true)}, target: "router"},
		{name: "current belongs to another owner", requests: map[string]persistedSecretRequest{
			"r-old": generatedRequest("r-old", "vault:shared", "router", nil, "", "ready", true),
			"r-new": generatedRequest("r-new", owner, "router.new", nil, "", "ready", true)}, target: "router"},
		{name: "replacement is a set secret", requests: map[string]persistedSecretRequest{
			"r-old": generatedRequest("r-old", owner, "router", nil, "", "ready", true),
			"r-new": generatedRequest("r-new", "vault:sets:a", "router.new", nil, "", "ready", true)}, target: "router"},
	}
	for _, tc := range refusals {
		t.Run("refuses when "+tc.name, func(t *testing.T) {
			visible := func(r persistedSecretRequest) bool { return true }
			plan := planPromote(tc.requests, visible, owner, tc.target)
			if plan.Refusal == "" || plan.Requests != nil {
				t.Fatalf("expected refusal, got %+v", plan)
			}
		})
	}
	t.Run("shared secrets of the same names stay untouched", func(t *testing.T) {
		requests := withPair(
			generatedRequest("a-shared", "vault:shared", "router", nil, "", "ready", true),
			generatedRequest("a-shared-new", "vault:shared", "router.new", nil, "", "ready", true),
			generatedRequest("a-shared-old", "vault:shared", "router.old", nil, "", "ready", true))
		plan := planPromote(requests, func(persistedSecretRequest) bool { return true }, owner, "router")
		if plan.Refusal != "" || plan.Current != "r-old" || plan.Next != "r-new" || plan.Previous != "" || len(plan.Requests) != 5 {
			t.Fatalf("got %+v", plan)
		}
	})
	t.Run("ignores unready and invisible secrets", func(t *testing.T) {
		requests := map[string]persistedSecretRequest{
			"r-old": generatedRequest("r-old", owner, "router", nil, "", "ready", true),
			"r-new": generatedRequest("r-new", owner, "router.new", nil, "", "pending", true),
		}
		if plan := planPromote(requests, ownerOnly(owner), owner, "router"); plan.Refusal == "" {
			t.Fatal("a pending replacement must not be promoted")
		}
	})
}
