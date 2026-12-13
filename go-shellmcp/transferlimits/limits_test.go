package transferlimits

import "testing"

func TestResolve(t *testing.T) {
	for _, tc := range []struct {
		previous Settings
		input    map[string]any
		want     Settings
	}{
		{Settings{}, nil, Defaults()},
		{Settings{}, map[string]any{"file_transfer_chunk_bytes": float64(32768), "file_transfer_concurrency": float64(2), "file_transfer_expiry_seconds": float64(60)}, Settings{32768, 2, 60}},
		{Settings{2048, 3, 10}, map[string]any{"file_transfer_chunk_bytes": 2048.5, "file_transfer_concurrency": "2", "file_transfer_expiry_seconds": 4}, Settings{2048, 3, 10}},
	} {
		if got := Resolve(tc.previous, tc.input); got != tc.want {
			t.Fatalf("got %+v want %+v", got, tc.want)
		}
	}
}
