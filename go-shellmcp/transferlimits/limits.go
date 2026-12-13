// Package transferlimits defines shared file-transfer settings and protocol bounds.
package transferlimits

import "encoding/json"

const (
	DefaultChunkBytes    = 1 << 20
	DefaultConcurrency   = 4
	DefaultExpirySeconds = 15 * 60
	MinChunkBytes        = 1024
	MaxChunkBytes        = DefaultChunkBytes
	MaxConcurrency       = 64
	MinExpirySeconds     = 5
	MaxExpirySeconds     = 86400
)

type Settings struct{ ChunkBytes, Concurrency, ExpirySeconds int }

func Defaults() Settings {
	return Settings{DefaultChunkBytes, DefaultConcurrency, DefaultExpirySeconds}
}

func bounded(v any, min, max int) (int, bool) {
	var n int64
	switch x := v.(type) {
	case int:
		n = int64(x)
	case float64:
		if x < float64(min) || x > float64(max) || x != float64(int64(x)) {
			return 0, false
		}
		n = int64(x)
	case json.Number:
		var err error
		n, err = x.Int64()
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	if n < int64(min) || n > int64(max) {
		return 0, false
	}
	return int(n), true
}

func Resolve(previous Settings, values map[string]any) Settings {
	if previous.ChunkBytes == 0 {
		previous.ChunkBytes = DefaultChunkBytes
	}
	if previous.Concurrency == 0 {
		previous.Concurrency = DefaultConcurrency
	}
	if previous.ExpirySeconds == 0 {
		previous.ExpirySeconds = DefaultExpirySeconds
	}
	if n, ok := bounded(values["file_transfer_chunk_bytes"], MinChunkBytes, MaxChunkBytes); ok {
		previous.ChunkBytes = n
	}
	if n, ok := bounded(values["file_transfer_concurrency"], 1, MaxConcurrency); ok {
		previous.Concurrency = n
	}
	if n, ok := bounded(values["file_transfer_expiry_seconds"], MinExpirySeconds, MaxExpirySeconds); ok {
		previous.ExpirySeconds = n
	}
	return previous
}
