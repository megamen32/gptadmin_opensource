package hub

import "testing"

// Table test for the mode of a secret_request call (finding 5): false and
// null mean absent, promote:true wins over the other arguments, and promote
// with generate is refused.
func TestSecretRequestModeOf(t *testing.T) {
	cases := []struct {
		name    string
		args    map[string]any
		want    secretRequestMode
		wantErr bool
	}{
		{"nothing", map[string]any{"name": "router"}, requestModeLookup, false},
		{"promote false is absent", map[string]any{"promote": false}, requestModeLookup, false},
		{"promote null is absent", map[string]any{"promote": nil}, requestModeLookup, false},
		{"generate false is absent", map[string]any{"generate": false}, requestModeLookup, false},
		{"generate true", map[string]any{"generate": true}, requestModeGenerate, false},
		{"generate object", map[string]any{"generate": map[string]any{"length": 16.0}}, requestModeGenerate, false},
		{"promote true", map[string]any{"promote": true, "name": "router"}, requestModePromote, false},
		{"promote true ignores generate false", map[string]any{"promote": true, "generate": false}, requestModePromote, false},
		{"promote true with generate", map[string]any{"promote": true, "generate": true}, "", true},
		{"promote must be boolean", map[string]any{"promote": "yes"}, "", true},
		{"generate object with bad length", map[string]any{"generate": map[string]any{"length": 4.0}}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := secretRequestModeOf(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("mode = %q, want %q", got, tc.want)
			}
		})
	}
}
