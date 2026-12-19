package hub

import (
	"strings"
	"testing"
)

func TestNativeOperationKey(t *testing.T) {
	const stable, legacy = "com.gptadmin/operationID", "com.gptadmin/idempotencyKey"
	claims := map[string]any{"sub": "owner", "client_id": "client", "connection_id": "lineage"}
	for _, tc := range []struct {
		name      string
		meta      map[string]any
		claims    map[string]any
		want      string
		wantError bool
	}{
		{name: "missing", want: ""},
		{name: "legacy untouched", meta: map[string]any{legacy: " explicit "}, want: "explicit"},
		{name: "operation", meta: map[string]any{stable: "one"}, claims: claims, want: "one"},
		{name: "compatible dual metadata", meta: map[string]any{stable: "one", legacy: "one"}, claims: claims, want: "one"},
		{name: "conflict", meta: map[string]any{stable: "one", legacy: "two"}, claims: claims, wantError: true},
		{name: "invalid legacy type", meta: map[string]any{stable: "one", legacy: []any{"one"}}, claims: claims, wantError: true},
		{name: "no lineage", meta: map[string]any{stable: "one"}, claims: map[string]any{"sub": "owner", "client_id": "client", "jti": "token"}, wantError: true},
		{name: "bad type", meta: map[string]any{stable: 1}, claims: claims, wantError: true},
		{name: "blank", meta: map[string]any{stable: " "}, claims: claims, wantError: true},
		{name: "surrounding spaces", meta: map[string]any{stable: " one "}, claims: claims, wantError: true},
		{name: "over limit", meta: map[string]any{stable: strings.Repeat("x", idempotencyKeyMax+1)}, claims: claims, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := nativeOperationKey(tc.meta, tc.claims)
			if got != tc.want || (err != nil) != tc.wantError {
				t.Errorf("got %q, err=%v; want %q, err=%v", got, err, tc.want, tc.wantError)
			}
		})
	}
}
