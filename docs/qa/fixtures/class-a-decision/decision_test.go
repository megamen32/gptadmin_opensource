package classaroute

import "testing"

func TestTrustedSingletonExactAndAuthorized(t *testing.T) {
	exact := Exact{"resource-one", "shell:fixture", "tool", "action", "schema-v1", `{"value":"fixture"}`}
	registration := LocalRegistration{exact, ScopeA, true, true, 1, "executor-a"}
	if got := Select(ExistingAllow, exact, registration, "executor-a"); got != Local {
		t.Fatalf("authorized exact singleton: %v", got)
	}
	for _, auth := range []ExistingAuth{ExistingDeny, AuthUnknown, ExistingAuth(99)} {
		if got := Select(auth, exact, registration, "executor-a"); got != Deny {
			t.Fatalf("non-allow %v produced %v", auth, got)
		}
	}
}
func TestUnknownOrderedMismatchedAndStaleKeepExistingAuthority(t *testing.T) {
	exact := Exact{"resource-one", "shell:fixture", "tool", "action", "schema-v1", `{"value":"fixture"}`}
	valid := LocalRegistration{exact, ScopeA, true, true, 1, "executor-a"}
	scenarios := []struct {
		name      string
		configure func(*LocalRegistration, *Exact, *string)
	}{
		{"class B", func(r *LocalRegistration, _ *Exact, _ *string) { r.Scope = ScopeB }},
		{"class C", func(r *LocalRegistration, _ *Exact, _ *string) { r.Scope = ScopeC }},
		{"unknown class", func(r *LocalRegistration, _ *Exact, _ *string) { r.Scope = ScopeUnknown }},
		{"unsupported class", func(r *LocalRegistration, _ *Exact, _ *string) { r.Scope = Scope(99) }},
		{"duplicate or multiple executors", func(r *LocalRegistration, _ *Exact, _ *string) { r.ExecutorCount = 2 }},
		{"absent executor", func(r *LocalRegistration, _ *Exact, _ *string) { r.ExecutorCount = 0 }},
		{"wrong executor", func(_ *LocalRegistration, _ *Exact, p *string) { *p = "executor-b" }},
		{"missing executor identity", func(r *LocalRegistration, _ *Exact, p *string) { r.PhysicalExecutor = ""; *p = "" }},
		{"stale", func(r *LocalRegistration, _ *Exact, _ *string) { r.Fresh = false }},
		{"registration disabled", func(r *LocalRegistration, _ *Exact, _ *string) { r.Enabled = false }},
		{"same target other resource", func(_ *LocalRegistration, q *Exact, _ *string) { q.Resource = "other" }},
		{"other target", func(_ *LocalRegistration, q *Exact, _ *string) { q.Target = "shell:other" }},
		{"other tool", func(_ *LocalRegistration, q *Exact, _ *string) { q.Tool = "other" }},
		{"other action", func(_ *LocalRegistration, q *Exact, _ *string) { q.Action = "other" }},
		{"schema revision changed", func(_ *LocalRegistration, q *Exact, _ *string) { q.Schema = "schema-v2" }},
		{"arguments changed", func(_ *LocalRegistration, q *Exact, _ *string) { q.CanonicalArgs = `{"value":"other"}` }},
		{"under-specified registered resource", func(r *LocalRegistration, q *Exact, _ *string) { q.Resource = ""; r.Exact.Resource = "" }},
	}
	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			r, q, p := valid, exact, "executor-a"
			s.configure(&r, &q, &p)
			if got := Select(ExistingAllow, q, r, p); got != NormalAuthority {
				t.Fatalf("ambiguous request selected %v", got)
			}
		})
	}
}
