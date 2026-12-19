package hub

import "testing"

func TestNativeOriginalLocalScopeRequiresEveryIndependentProof(t *testing.T) {
	pin := nativeOriginalLocalBinding{
		Subject: "owner-provisioned-operator", Client: "qa-client", Connection: "qa-connection",
		Profile: "local-native-fixture", ProfileRevision: 7, Domain: "local-domain",
		Executor: "local-executor-id", ExecutorFingerprint: "local-registered-fingerprint",
		Tool: "shell_exec", Action: "literal_argv", Signer: [32]byte{1}, Owner: [32]byte{2}, RightsRevision: 4,
	}
	good := nativeOriginalLocalProof{
		Binding: pin, Standalone: true, AuthenticatedCaller: true, PinnedLocalExecutor: true,
		ExactEnvelopeVerified: true, ArgsAuthorized: true, LocalRightsVerified: true,
		OperationID: [16]byte{1}, ClientSequence: 11,
	}
	if !nativeOriginalLocalPermitted(&pin, good) {
		t.Fatal("fully matched independent local scope denied")
	}
	if nativeOriginalLocalPermitted(nil, good) {
		t.Fatal("missing explicit owner-provisioned scope enabled admission")
	}
	tests := map[string]func(*nativeOriginalLocalProof){
		"non-standalone":          func(v *nativeOriginalLocalProof) { v.Standalone = false },
		"unauthenticated bearer":  func(v *nativeOriginalLocalProof) { v.AuthenticatedCaller = false },
		"unverified recipient":    func(v *nativeOriginalLocalProof) { v.PinnedLocalExecutor = false },
		"unverified wire":         func(v *nativeOriginalLocalProof) { v.ExactEnvelopeVerified = false },
		"normal ACL refused":      func(v *nativeOriginalLocalProof) { v.ArgsAuthorized = false },
		"no current Rights proof": func(v *nativeOriginalLocalProof) { v.LocalRightsVerified = false },
		"wrong subject":           func(v *nativeOriginalLocalProof) { v.Binding.Subject = "foreign" },
		"wrong client":            func(v *nativeOriginalLocalProof) { v.Binding.Client = "foreign" },
		"wrong connection":        func(v *nativeOriginalLocalProof) { v.Binding.Connection = "foreign" },
		"stale profile":           func(v *nativeOriginalLocalProof) { v.Binding.ProfileRevision-- },
		"wrong domain":            func(v *nativeOriginalLocalProof) { v.Binding.Domain = "foreign" },
		"rotated executor pin":    func(v *nativeOriginalLocalProof) { v.Binding.ExecutorFingerprint = "rotated" },
		"wrong tool":              func(v *nativeOriginalLocalProof) { v.Binding.Tool = "arbitrary-tool" },
		"wrong action":            func(v *nativeOriginalLocalProof) { v.Binding.Action = "shell-command" },
		"wrong signer":            func(v *nativeOriginalLocalProof) { v.Binding.Signer = [32]byte{3} },
		"wrong owner":             func(v *nativeOriginalLocalProof) { v.Binding.Owner = [32]byte{3} },
		"stale Rights":            func(v *nativeOriginalLocalProof) { v.Binding.RightsRevision-- },
		"zero operation":          func(v *nativeOriginalLocalProof) { v.OperationID = [16]byte{} },
		"zero sequence":           func(v *nativeOriginalLocalProof) { v.ClientSequence = 0 },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			v := good
			change(&v)
			if nativeOriginalLocalPermitted(&pin, v) {
				t.Fatal("mismatched or missing evidence admitted")
			}
		})
	}
	t.Run("equal empty scope is not a trusted pin", func(t *testing.T) {
		v := good
		v.Binding = nativeOriginalLocalBinding{}
		if nativeOriginalLocalPermitted(&v.Binding, v) {
			t.Fatal("zero-valued pin admitted")
		}
	})
	t.Run("matching unsupported action stays denied", func(t *testing.T) {
		v := good
		v.Binding.Action = "shell-command"
		if nativeOriginalLocalPermitted(&v.Binding, v) {
			t.Fatal("scope admitted a different action")
		}
	})
}
